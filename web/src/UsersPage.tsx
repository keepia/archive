import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent, type ReactNode, type RefObject } from "react";
import { flushSync } from "react-dom";
import {
  Button,
  Checkbox,
  CodeSnippet,
  InlineNotification,
  MenuItem,
  MenuItemDivider,
  ProgressBar,
  RadioButton,
  RadioButtonGroup,
  SelectItem,
  SkeletonText,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableHeader,
  TableRow,
  Tag,
  Tile,
} from "@carbon/react";
import { TextInput } from "./fields";
import { Select } from "./selectField";
import { Add } from "@carbon/icons-react";
import { EncryptionTag, SwitchOnModal } from "./AccountEncryption";
import { addressApi, type UserAddressAccess } from "./addressApi";
import { addressText, breakable, periodText } from "./addressText";
import { ApiKeyItems } from "./ApiKeys";
import { DeviceItems, useDeviceRevokes } from "./Devices";
import type { Device } from "./deviceApi";
import { ApiError, apiKeyApi, usersApi, type ApiKey, type GeneratedPassword, type ManagedUser } from "./api";
import { AppModal, DangerModal, HiddenSubmit } from "./DangerModal";
import { encryptionText } from "./encryptionText";
import { formatCount, relativeTime, shortDate, storageSize } from "./format";
import { t } from "./i18n";
import { Loading } from "./lazyView";
import { AppLink, DetailHeader, RowMenu, SummaryTiles, useMenuButtons, usePageFocus } from "./settingsParts";
import { settingsText } from "./settingsText";
import { LockHint, SmtpCredentialsAdmin } from "./SmtpCredentials";
import { smtpApi, type AdminSMTPCredential } from "./smtpApi";
import { TableSkeleton } from "./tableSkeleton";
import { formatState, parseState, useViewState } from "./urlState";
import { groupsApi, userAdminApi, type CustomerGroup, type Separation, type UserAccount } from "./userAdminApi";
import { usersText } from "./usersText";

/**
 * The text of a failed request. A user named by a legal hold gets a sentence
 * of its own with the holds' IDs (holdIds), not the server's text.
 */
const message = (err: unknown) => {
  if (err instanceof ApiError && err.body.code === "on_hold") {
    const ids = Array.isArray(err.body.holdIds) ? err.body.holdIds.filter((id): id is number => typeof id === "number") : [];
    return t.userOnHold(ids);
  }
  return t.failed(err instanceof Error ? err.message : String(err));
};

/** A confirmation that is open: what it does, and for whom. */
type Asking = { kind: "reset" | "lock" | "twoFactor" | "passkeys" | "remove" | "group"; user: ManagedUser } | null;

/** A Modal of the Groups section that is open (#470). */
type GroupAsking = { kind: "add" } | { kind: "rename" | "remove" | "encryption"; group: CustomerGroup } | null;

/** The URL of a user's detail page, or of the list. */
const hrefOf = (id = "") => formatState({ ...parseState(""), view: "users", id });

/** The role in words: admin, auditor (#393) or user. */
const roleOf = (user: ManagedUser) => (user.admin ? t.roleAdmin : user.auditor ? usersText().roleAuditorTag : t.roleUser);

const RoleTag = ({ user }: { user: ManagedUser }) => (
  <Tag size="sm" type={user.admin ? "purple" : user.auditor ? "teal" : "gray"}>
    {roleOf(user)}
  </Tag>
);

const StateTag = ({ user }: { user: ManagedUser }) =>
  user.locked ? (
    <Tag size="sm" type="red">
      {t.stateLocked}
    </Tag>
  ) : user.mustChangePassword ? (
    <Tag size="sm" type="warm-gray">
      {t.stateMustChange}
    </Tag>
  ) : (
    <Tag size="sm" type="green">
      {t.stateActive}
    </Tag>
  );

const lastLogin = (u: ManagedUser) => (u.lastLoginAt ? relativeTime(u.lastLoginAt) : t.never);

/**
 * User management for admins: logins only, never other users' mail. The
 * list is a table; each user has a detail page (?view=users&id=NAME) with
 * the same actions and the user's API keys.
 */
export function UsersPage() {
  const [state, update] = useViewState();
  const [users, setUsers] = useState<ManagedUser[] | null>(null);
  const [error, setError] = useState("");
  const [adding, setAdding] = useState(false);
  const [generated, setGenerated] = useState<GeneratedPassword | null>(null);
  const [asking, setAsking] = useState<Asking>(null);
  const [keys, setKeys] = useState<ApiKey[]>([]);
  // Customer groups (#470): their UI shows only while there are two or more.
  const [groups, setGroups] = useState<CustomerGroup[]>([]);
  const [groupAsking, setGroupAsking] = useState<GroupAsking>(null);
  const [groupFilter, setGroupFilter] = useState("");
  const [done, setDone] = useState("");
  // Every smtp account's SMTP secrets and journal addresses (#395 Q2), and
  // after a lock how many of the locked user's still work, with a link to them.
  const [secrets, setSecrets] = useState<AdminSMTPCredential[]>([]);
  const [lockHint, setLockHint] = useState<{ user: string; secrets: number; journal: number } | null>(null);
  const [toSecrets, setToSecrets] = useState(false);
  const menus = useMenuButtons();
  const heading = useRef<HTMLHeadingElement>(null);
  const groupsHeading = useRef<HTMLHeadingElement>(null);
  // Encryption… of the one-group Encryption section (pklnx/archivum#118).
  const encryptionButton = useRef<HTMLButtonElement>(null);
  const secretsHeading = useRef<HTMLHeadingElement>(null);
  const us = usersText();

  const reload = useCallback(async () => {
    const [listed] = await Promise.all([
      usersApi.list().then(
        (u) => {
          setUsers(u);
          setError("");
        },
        (err: unknown) => setError(message(err)),
      ),
      apiKeyApi.listAll().then(setKeys, () => setKeys([])),
      groupsApi.list().then(setGroups, () => setGroups([])),
      smtpApi.listAll().then(setSecrets, () => setSecrets([])),
    ]);
    return listed;
  }, []);
  const multi = groups.length >= 2;
  // The only group, while there is exactly one (pklnx/archivum#118).
  const onlyGroup = groups.length === 1 ? groups[0] : undefined;
  // A filter of a group that is gone (or of a single group left) shows all.
  const filtered = multi && groups.some((g) => String(g.id) === groupFilter) ? groupFilter : "";
  useEffect(() => {
    void reload();
  }, [reload]);

  // The error of a failed action is set after the reload, whose success
  // would clear it otherwise. Resolves to whether the action succeeded.
  const run = async (action: () => Promise<unknown>) => {
    setError("");
    setDone("");
    setLockHint(null);
    let failure = "";
    try {
      await action();
    } catch (err) {
      failure = message(err);
    }
    await reload();
    if (failure) setError(failure);
    return !failure;
  };

  const detail = users && state.id ? users.find((u) => u.name === state.id) : undefined;
  // A user that does not exist (any more) returns to the list.
  const unknown = users !== null && state.id !== "" && !detail;
  useEffect(() => {
    if (unknown) update({ id: "" }, { replace: true });
  }, [unknown, update]);
  usePageFocus(users === null ? null : detail ? `user:${detail.name}` : "list", heading);
  // The lock hint's link: the list's SMTP secrets get the focus once shown.
  // A passive effect, so it runs after the page change's focus on the h1.
  const secretsShown = !detail && users !== null && secrets.length > 0;
  useEffect(() => {
    if (!toSecrets || !secretsShown) return;
    secretsHeading.current?.focus();
    secretsHeading.current?.scrollIntoView?.({ block: "start" });
    setToSecrets(false);
  }, [toSecrets, secretsShown]);

  // The section reports the revoke itself; the list reloads either way.
  const revokeSecret = async (c: AdminSMTPCredential) => {
    try {
      await smtpApi.revokeAny(c.id);
    } finally {
      void reload();
    }
  };

  const ask = (kind: NonNullable<Asking>["kind"], user: ManagedUser) => setAsking({ kind, user });
  const focusBack = () => (asking && menus.button(asking.user.name)) ?? heading.current;
  const open = (name: string) => update({ id: name });
  const toList = (replace = false) => update({ id: "" }, { replace });

  /** The actions of the menu, for a row and for the detail page. */
  const items = (u: ManagedUser, withReset: boolean) => (
    <>
      {withReset && <MenuItem label={t.resetPassword} onClick={() => ask("reset", u)} />}
      <MenuItem label={u.locked ? t.unlock : t.lock} onClick={() => (u.locked ? void run(() => userAdminApi.setLocked(u.name, false)) : ask("lock", u))} />
      {/* An auditor's role is fixed (#393). */}
      {!u.auditor && <MenuItem label={u.admin ? t.removeAdmin : t.makeAdmin} onClick={() => void run(() => userAdminApi.setAdmin(u.name, !u.admin))} />}
      {multi && <MenuItem label={us.changeGroup} onClick={() => ask("group", u)} />}
      {u.twoFactorEnabled && <MenuItem label={t.twoFactorReset} onClick={() => ask("twoFactor", u)} />}
      {u.passkeys > 0 && <MenuItem label={t.removePasskeys} onClick={() => ask("passkeys", u)} />}
      <MenuItemDivider />
      <MenuItem label={t.removeUser} kind="danger" onClick={() => ask("remove", u)} />
    </>
  );

  const notices = (
    <>
      {generated && <GeneratedPanel value={generated} done={() => setGenerated(null)} />}
      {done && <p role="status">{done}</p>}
      {lockHint && (
        <LockHint
          user={lockHint.user}
          secrets={lockHint.secrets}
          journal={lockHint.journal}
          href={hrefOf()}
          open={() => {
            if (state.id) toList();
            setToSecrets(true);
          }}
        />
      )}
      {error && (
        <p role="alert" className="app-text-error">
          {error}
        </p>
      )}
    </>
  );

  return (
    <div className="accounts-page">
      <div className="page page--wide">
        {detail ? (
          <UserDetail
            user={detail}
            group={multi ? detail.group.name : null}
            keys={keys.filter((k) => k.user === detail.name)}
            heading={heading}
            notices={notices}
            toList={() => toList()}
            openProfile={() => update({ view: "profile" })}
            reset={() => ask("reset", detail)}
            menu={
              !detail.self && (
                <RowMenu label={t.userActions(detail.name)} register={menus.register(detail.name)}>
                  {items(detail, false)}
                </RowMenu>
              )
            }
            revoke={(k) => run(() => apiKeyApi.revokeAny(k.id))}
          />
        ) : (
          <>
            <header className="page-header">
              <div className="page-header__row">
                <h1 ref={heading} tabIndex={-1} className="page-header__title type-heading-04 app-page-title">
                  {t.usersTitle}
                </h1>
                <div className="page-header__actions">
                  <Button kind="primary" renderIcon={Add} onClick={() => setAdding(true)}>
                    {t.addUser}
                  </Button>
                </div>
              </div>
              <p className="page-header__intro app-text-secondary">{t.adminsSeeNoMail}</p>
            </header>
            {notices}
            {!users && !error && (
              <TableSkeleton
                columns={[
                  { header: t.colUser },
                  { header: t.colRole, wide: true },
                  { header: t.colState },
                  { header: t.colSignIn, wide: true },
                  { header: t.colAccounts, wide: true },
                  { header: t.colLastLogin, wide: true },
                  { header: "" },
                ]}
              />
            )}
            {users && multi && (
              <Select
                id="users-group-filter"
                className="users-filter"
                labelText={us.colGroup}
                value={filtered}
                onChange={(e) => setGroupFilter(e.target.value)}
              >
                <SelectItem value="" text={us.allGroups} />
                {groups.map((g) => (
                  <SelectItem key={g.id} value={String(g.id)} text={g.name} />
                ))}
              </Select>
            )}
            {users && (
              <UserTable
                users={filtered ? users.filter((u) => String(u.group.id) === filtered) : users}
                withGroup={multi}
                open={open}
                menu={(u) => (
                  <RowMenu label={t.userActions(u.name)} register={menus.register(u.name)}>
                    {items(u, true)}
                  </RowMenu>
                )}
              />
            )}
            {secretsShown && <SmtpCredentialsAdmin credentials={secrets} heading={secretsHeading} revoke={revokeSecret} />}
            {users && multi && (
              <GroupsSection
                groups={groups}
                heading={groupsHeading}
                add={() => setGroupAsking({ kind: "add" })}
                menu={(g) => (
                  <RowMenu label={us.groupActions(g.name)} register={menus.register(`group:${g.id}`)}>
                    <MenuItem label={us.renameGroup} onClick={() => setGroupAsking({ kind: "rename", group: g })} />
                    <MenuItem label={us.groupEncryption} onClick={() => setGroupAsking({ kind: "encryption", group: g })} />
                    <MenuItem label={us.removeGroup} kind="danger" disabled={g.users > 0} onClick={() => setGroupAsking({ kind: "remove", group: g })} />
                  </RowMenu>
                )}
              />
            )}
            {/* One group (pklnx/archivum#118): no groups are shown (#470), only its encryption settings. */}
            {users && onlyGroup && (
              <GroupEncryptionSection group={onlyGroup} button={encryptionButton} open={() => setGroupAsking({ kind: "encryption", group: onlyGroup })} />
            )}
          </>
        )}
      </div>

      {adding && (
        <AddUserModal
          groups={multi ? groups : []}
          initialGroup={filtered}
          cancel={() => setAdding(false)}
          added={(g) => {
            setAdding(false);
            setGenerated(g);
            void reload();
          }}
        />
      )}
      {asking?.kind === "reset" && (
        <ResetPasswordModal
          user={asking.user}
          returnFocus={focusBack}
          cancel={() => setAsking(null)}
          confirm={(removePasskeys, revokeApiKeys) => {
            const name = asking.user.name;
            setAsking(null);
            void run(async () => setGenerated(await userAdminApi.resetPassword(name, removePasskeys, revokeApiKeys)));
          }}
        />
      )}
      {asking?.kind === "group" && (
        <ChangeGroupModal
          user={asking.user}
          groups={groups}
          returnFocus={focusBack}
          cancel={() => setAsking(null)}
          confirm={async (to) => {
            const name = asking.user.name;
            const ended = await userAdminApi.setGroup(name, to.id);
            setAsking(null);
            void run(async () => setDone(us.groupChanged(name, to.name, ended.sharesEnded, ended.grantsRevoked ?? 0, ended.addressAccessEnded ?? 0)));
          }}
          failed={(err) => {
            setAsking(null);
            void run(() => Promise.reject(err));
          }}
        />
      )}
      {groupAsking?.kind === "encryption" && (
        <GroupEncryptionModal
          group={groupAsking.group}
          single={onlyGroup !== undefined}
          returnFocus={() => menus.button(`group:${groupAsking.group.id}`) ?? encryptionButton.current ?? groupsHeading.current}
          cancel={() => setGroupAsking(null)}
          saved={async () => {
            setGroupAsking(null);
            setError("");
            setDone("");
            await reload();
          }}
          changed={() => void reload()}
        />
      )}
      {groupAsking && groupAsking.kind !== "remove" && groupAsking.kind !== "encryption" && (
        <GroupNameModal
          group={groupAsking.kind === "rename" ? groupAsking.group : null}
          cancel={() => setGroupAsking(null)}
          save={async (name, deduplicate) => {
            if (groupAsking.kind === "rename") await groupsApi.rename(groupAsking.group.id, name);
            else await groupsApi.create(name, deduplicate);
            setGroupAsking(null);
            setError("");
            setDone("");
            await reload();
          }}
        />
      )}
      {groupAsking?.kind === "remove" && (
        <DangerModal
          size="xs"
          modalHeading={us.removeGroupTitle(groupAsking.group.name)}
          primaryButtonText={us.removeGroup}
          secondaryButtonText={t.cancel}
          returnFocus={() => groupsHeading.current}
          onRequestClose={() => setGroupAsking(null)}
          onRequestSubmit={() => {
            const { id } = groupAsking.group;
            setGroupAsking(null);
            void run(() => groupsApi.remove(id));
          }}
        >
          <p>{us.removeGroupText}</p>
        </DangerModal>
      )}
      {asking && asking.kind !== "reset" && asking.kind !== "group" && (
        <ConfirmUser
          asking={asking}
          returnFocus={focusBack}
          cancel={() => setAsking(null)}
          confirm={() => {
            const { kind, user } = asking;
            setAsking(null);
            const name = user.name;
            if (kind === "lock")
              void run(async () => {
                // A lock does not stop the user's SMTP secrets (#395 decision 9)
                // and journal addresses (pklnx/archivum#21).
                const { secrets, journal } = await userAdminApi.setLocked(name, true);
                if (secrets + journal > 0) setLockHint({ user: name, secrets, journal });
              });
            else if (kind === "twoFactor") void run(() => userAdminApi.reset2FA(name));
            else if (kind === "passkeys") void run(() => userAdminApi.removePasskeys(name));
            else {
              // Removed from its detail page: the list replaces the page.
              // Removed from its row: the row goes, and the focus goes to
              // the list's h1 instead of falling to the body.
              const fromDetail = state.id === name;
              // An auditor's removal ends its grants (#393): they are named.
              void run(async () => {
                const ended = await userAdminApi.remove(name);
                if (user.auditor) setDone(us.auditorRemoved(name, ended));
              }).then((ok) => {
                if (ok && fromDetail) toList(true);
                else if (ok) heading.current?.focus();
              });
            }
          }}
        />
      )}
    </div>
  );
}

/**
 * The users as a table. The name is the row header and links to the user's
 * page; the own row has no menu. Below 42rem the secondary columns give way
 * to a second line under the name.
 */
function UserTable({
  users,
  withGroup,
  open,
  menu,
}: {
  users: ManagedUser[];
  withGroup: boolean;
  open: (name: string) => void;
  menu: (u: ManagedUser) => ReactNode;
}) {
  const us = usersText();
  return (
    <TableContainer className="users-table app-table">
      <Table aria-label={t.usersTitle} size="lg" overflowMenuOnHover={false}>
        <TableHead>
          <TableRow>
            <TableHeader>{t.colUser}</TableHeader>
            <TableHeader className="app-wide-only">{t.colRole}</TableHeader>
            {withGroup && <TableHeader className="app-wide-only">{us.colGroup}</TableHeader>}
            <TableHeader>{t.colState}</TableHeader>
            <TableHeader className="app-wide-only">{t.colSignIn}</TableHeader>
            <TableHeader className="app-wide-only">{t.colAccounts}</TableHeader>
            <TableHeader className="app-wide-only">{t.colLastLogin}</TableHeader>
            <TableHeader>
              <span className="cds--visually-hidden">{t.colActions}</span>
            </TableHeader>
          </TableRow>
        </TableHead>
        <TableBody>
          {users.map((u) => (
            <TableRow key={u.name}>
              <TableHeader scope="row">
                <AppLink href={hrefOf(u.name)} go={() => open(u.name)} className="users-table__name">
                  {u.name}
                </AppLink>
                {u.self && <span className="app-text-secondary"> ({t.you})</span>}
                {u.self && <span className="users-table__hint app-text-secondary app-text-small">{t.selfHint}</span>}
                <span className="users-table__more app-narrow-only app-text-secondary app-text-small">
                  <span>
                    {roleOf(u)} · {withGroup && `${u.group.name} · `}
                    {lastLogin(u)}
                  </span>
                  {u.failingAccounts > 0 && (
                    <span>
                      <Tag size="sm" type="red">
                        {t.failingCount(u.failingAccounts)}
                      </Tag>
                    </span>
                  )}
                </span>
              </TableHeader>
              <TableCell className="app-wide-only">
                <RoleTag user={u} />
              </TableCell>
              {withGroup && <TableCell className="app-wide-only">{u.group.name}</TableCell>}
              <TableCell>
                <StateTag user={u} />
              </TableCell>
              <TableCell className="app-wide-only">
                <span className="users-table__lines">
                  <span>{u.twoFactorEnabled ? t.twoFactorShortOn : t.twoFactorShortOff}</span>
                  {u.passkeys > 0 && <span className="app-text-secondary">{t.passkeyCount(u.passkeys)}</span>}
                  {u.apiKeys > 0 && <span className="app-text-secondary">{t.apiKeyCount(u.apiKeys)}</span>}
                </span>
              </TableCell>
              <TableCell className="app-wide-only">
                <span className="users-table__lines">
                  <span className="app-tabular">{u.accounts}</span>
                  {u.failingAccounts > 0 && (
                    <span>
                      <Tag size="sm" type="red">
                        {t.failingCount(u.failingAccounts)}
                      </Tag>
                    </span>
                  )}
                </span>
              </TableCell>
              <TableCell className="app-wide-only">{lastLogin(u)}</TableCell>
              <TableCell className="cds--table-column-menu">{!u.self && menu(u)}</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </TableContainer>
  );
}

/**
 * A user's page: the role and state, Reset password and the other actions,
 * the summary tiles, the API keys and devices with Revoke. The own user's
 * page has no user actions (they are on the profile), but keeps Revoke for
 * the own API keys; it has no Devices section, since the own devices are on
 * the profile's Devices tab.
 */
function UserDetail({
  user,
  group,
  keys,
  heading,
  notices,
  toList,
  openProfile,
  reset,
  menu,
  revoke,
}: {
  user: ManagedUser;
  /** The user's group, shown while there are two or more; else null. */
  group: string | null;
  keys: ApiKey[];
  heading: RefObject<HTMLHeadingElement | null>;
  notices: ReactNode;
  toList: () => void;
  openProfile: () => void;
  reset: () => void;
  menu: ReactNode;
  revoke: (k: ApiKey) => Promise<unknown>;
}) {
  const s = settingsText();
  const id = useId();
  const keysHeading = useRef<HTMLHeadingElement>(null);
  // After a revoke, the key's Revoke button is gone: the focus goes to the
  // section's heading once the reloaded keys are shown.
  const [revoked, setRevoked] = useState(0);
  useLayoutEffect(() => {
    if (revoked > 0) keysHeading.current?.focus();
  }, [revoked]);
  return (
    <>
      <DetailHeader
        parent={{ label: t.usersTitle, href: hrefOf(), go: toList }}
        title={user.name}
        heading={heading}
        tags={
          <>
            <RoleTag user={user} />
            <StateTag user={user} />
          </>
        }
        actions={
          !user.self && (
            <Button kind="tertiary" onClick={reset}>
              {t.resetPassword}
            </Button>
          )
        }
        menu={menu}
      >
        {user.self && (
          <p className="page-header__intro app-text-secondary">
            {t.selfHint}{" "}
            <AppLink href="?view=profile" go={openProfile}>
              {s.openProfile}
            </AppLink>
          </p>
        )}
      </DetailHeader>
      {notices}
      <SummaryTiles
        items={[
          {
            label: t.colAccounts,
            value: (
              <span className="app-inline-list">
                <span className="app-tabular">{user.accounts}</span>
                {user.failingAccounts > 0 && (
                  <Tag size="sm" type="red">
                    {t.failingCount(user.failingAccounts)}
                  </Tag>
                )}
              </span>
            ),
          },
          { label: t.colLastLogin, value: lastLogin(user) },
          { label: t.twoFactor, value: user.twoFactorEnabled ? t.twoFactorStateOn : t.twoFactorStateOff },
          { label: t.passkeys, value: <span className="app-tabular">{user.passkeys}</span> },
          { label: s.created, value: shortDate(user.createdAt) },
          ...(group === null ? [] : [{ label: usersText().colGroup, value: group }]),
        ]}
      />
      <section className="page__section" aria-labelledby={`${id}-keys`}>
        <h2 id={`${id}-keys`} ref={keysHeading} tabIndex={-1} className="type-heading-03 app-page-title">
          {t.apiKeys}
        </h2>
        {keys.length === 0 ? (
          <p className="app-text-secondary">{t.apiKeyNone}</p>
        ) : (
          <ApiKeyItems keys={keys} revoke={(k) => void revoke(k).then(() => setRevoked((n) => n + 1))} />
        )}
      </section>
      {/* Keyed by user: the state of an earlier user, an open dialog and late answers must not reach another user's section (pklnx/archivum#153). */}
      {/* The own devices are in the profile: the server refuses the own user here (403). */}
      {!user.self && <UserDevicesSection key={`devices-${user.name}`} user={user.name} />}
      <UserAccountsSection key={user.name} user={user.name} />
      <UserAddressAccessSection key={`address-${user.name}`} user={user.name} />
    </>
  );
}

/**
 * The Devices section of a user's page (#184, part 3): the apps the user
 * signed in through the browser, with Revoke for each active one, Delete
 * offline copy for one with a locked copy, and Revoke all, which also cancels sign-ins confirmed but not yet picked up
 * by their app. Both ask first. Each revoke is said in the section's
 * status line, with the device's or the user's name; after a revoke the
 * focus goes to the next device's button (else the previous one's, else
 * the heading), after Revoke all to the heading. A focus lost with
 * the reload after it goes to the heading too (useDeviceRevokes).
 */
function UserDevicesSection({ user }: { user: string }) {
  const id = useId();
  const [devices, setDevices] = useState<Device[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [error, setError] = useState("");
  const [askingAll, setAskingAll] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);

  const load = useCallback(
    (signal?: AbortSignal) =>
      userAdminApi.devices(user, signal).then(
        (list) => {
          setDevices(list);
          setLoadError("");
        },
        (err: unknown) => {
          if (signal?.aborted) return;
          setLoadError(message(err));
        },
      ),
    [user],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  const { shown, buttonRef, revoke, revokeAll, status } = useDeviceRevokes({
    devices,
    reload: () => load(),
    name: () => heading.current,
    fail: (err) => setError(err === null ? "" : message(err)),
  });
  const active = shown.some((d) => d.state === "active");

  return (
    <section className="page__section" aria-labelledby={`${id}-devices`}>
      <h2 id={`${id}-devices`} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
        {t.devices}
      </h2>
      {error && (
        <p role="alert" className="app-text-error">
          {error}
        </p>
      )}
      {loadError ? (
        <p role="alert" className="app-text-error">
          {loadError}
        </p>
      ) : devices === null ? (
        <Loading announce={false}>
          <SkeletonText paragraph lineCount={2} />
        </Loading>
      ) : shown.length === 0 ? (
        <p className="app-text-secondary">{t.deviceNone}</p>
      ) : (
        <>
          <DeviceItems devices={shown} buttonRef={buttonRef} revoke={(d) => void revoke(d, () => userAdminApi.revokeDevice(user, d.id))} />
          {active && (
            <div>
              <Button kind="danger--tertiary" size="sm" onClick={() => setAskingAll(true)}>
                {t.deviceRevokeAll}
              </Button>
            </div>
          )}
        </>
      )}
      {status}
      {askingAll && (
        <DangerModal
          size="xs"
          modalHeading={t.deviceRevokeAllTitle(user)}
          primaryButtonText={t.deviceRevokeAll}
          secondaryButtonText={t.cancel}
          returnFocus={() => heading.current}
          onRequestClose={() => setAskingAll(false)}
          onRequestSubmit={() => {
            setAskingAll(false);
            void revokeAll(user, () => userAdminApi.revokeDevices(user));
          }}
        >
          <p>{t.deviceRevokeAllText}</p>
        </DangerModal>
      )}
    </section>
  );
}

/**
 * The Accounts section of a user's page (pklnx/archivum#118): the accounts
 * the user owns with their content encryption, and Switch on… for one that
 * is off or being switched off. Switching off stays with the owner (on
 * their Accounts page). The skeleton shows only while the list of this
 * user has not loaded: it is the only loading part of the page, so it
 * announces itself; a reload after a switch keeps the table.
 */
function UserAccountsSection({ user }: { user: string }) {
  const e = encryptionText();
  const us = usersText();
  const id = useId();
  const [accounts, setAccounts] = useState<UserAccount[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [error, setError] = useState("");
  const [asking, setAsking] = useState<UserAccount | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const buttons = useRef(new Map<string, HTMLButtonElement>());
  // After a switch the account's button is gone: the focus goes to the
  // section's heading once the reloaded list is shown.
  const switched = useRef(false);

  const load = useCallback(
    (signal?: AbortSignal) =>
      userAdminApi.accounts(user, signal).then(
        (list) => {
          setAccounts(list);
          setLoadError("");
        },
        (err: unknown) => {
          if (signal?.aborted) return;
          setLoadError(message(err));
        },
      ),
    [user],
  );
  useEffect(() => {
    const ctl = new AbortController();
    setAccounts(null);
    setLoadError("");
    setError("");
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);
  useEffect(() => {
    if (!switched.current || accounts === null) return;
    switched.current = false;
    heading.current?.focus();
  }, [accounts]);

  return (
    <section className="page__section" aria-labelledby={`${id}-accounts`}>
      <h2 id={`${id}-accounts`} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
        {t.colAccounts}
      </h2>
      <p className="app-text-secondary">{us.accountsHelp}</p>
      {error && (
        <p role="alert" className="app-text-error">
          {error}
        </p>
      )}
      {loadError ? (
        <p role="alert" className="app-text-error">
          {loadError}
        </p>
      ) : accounts === null ? (
        <TableSkeleton columns={[{ header: t.colName }, { header: e.title }, { header: "" }]} />
      ) : accounts.length === 0 ? (
        <p className="app-text-secondary">{t.noAccounts}</p>
      ) : (
        <TableContainer className="users-table app-table app-row-actions">
          <Table aria-label={t.colAccounts} size="lg">
            <TableHead>
              <TableRow>
                <TableHeader>{t.colName}</TableHeader>
                <TableHeader>{e.title}</TableHeader>
                <TableHeader>
                  <span className="cds--visually-hidden">{t.colActions}</span>
                </TableHeader>
              </TableRow>
            </TableHead>
            <TableBody>
              {accounts.map((a) => (
                <TableRow key={a.name}>
                  <TableHeader scope="row">
                    <span className="app-inline-list">
                      <span className="users-table__name">{a.name}</span>
                      {a.removed && (
                        <Tag size="sm" type="gray">
                          {t.removed}
                        </Tag>
                      )}
                    </span>
                  </TableHeader>
                  <TableCell>{a.encryption === "off" ? e.tagOff : <EncryptionTag account={a} />}</TableCell>
                  <TableCell>
                    {!a.removed && (a.encryption === "off" || a.encryption === "disabling") && (
                      <Button
                        ref={(el: HTMLButtonElement | null) => {
                          if (el) buttons.current.set(a.name, el);
                          else buttons.current.delete(a.name);
                        }}
                        kind="ghost"
                        size="sm"
                        onClick={() => {
                          setError("");
                          setAsking(a);
                        }}
                      >
                        {e.switchOn}{" "}
                        <span className="cds--visually-hidden">{a.name}</span>
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}
      {asking && (
        <SwitchOnModal
          account={asking}
          owner={user}
          separate={!asking.ownStore}
          returnFocus={() => buttons.current.get(asking.name) ?? heading.current}
          cancel={() => setAsking(null)}
          done={() => {
            switched.current = true;
            setAsking(null);
            void load();
          }}
          failed={(msg) => {
            setAsking(null);
            setError(msg);
            void load();
          }}
        />
      )}
    </section>
  );
}

/**
 * The section "Access by address" of a user's page (pklnx/archivum#128):
 * the journal mail the user reads by address, as owner/account, address and
 * period, read only, with Remove; only the account's owner gives it. A
 * removal is said in the section's status line, which stays in place; the
 * focus then goes to the next row's Remove (the previous one's for the
 * last row), or to the heading when no row is left. The skeleton does not
 * announce itself: the Accounts section's does.
 */
function UserAddressAccessSection({ user }: { user: string }) {
  const ad = addressText();
  const id = useId();
  const [entries, setEntries] = useState<UserAddressAccess[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [error, setError] = useState("");
  const [done, setDone] = useState("");
  // The status line comes with the first Remove and stays, so it is in
  // place before its text (a status that appears with its text may not be
  // announced) and the page opens with no status but the skeleton's.
  const [speaking, setSpeaking] = useState(false);
  const [busy, setBusy] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);
  const buttons = useRef(new Map<number, HTMLButtonElement>());

  const load = useCallback(
    (signal?: AbortSignal) =>
      addressApi.ofUser(user, signal).then(
        (list) => {
          setEntries(list);
          setLoadError("");
        },
        (err: unknown) => {
          if (signal?.aborted) return;
          setLoadError(message(err));
        },
      ),
    [user],
  );
  useEffect(() => {
    const ctl = new AbortController();
    void load(ctl.signal);
    return () => ctl.abort();
  }, [load]);

  // The Remove buttons are never disabled while a request runs: a disabled
  // button loses the focus (to the body); a second press waits instead.
  const remove = async (e: UserAddressAccess) => {
    if (busy) return;
    const list = entries ?? [];
    const at = list.findIndex((x) => x.id === e.id);
    const next = list[at + 1] ?? list[at - 1];
    setBusy(true);
    setSpeaking(true);
    setError("");
    setDone("");
    try {
      await addressApi.remove(e.id);
      // The row goes at once, so the focus never stays on a removed button.
      flushSync(() => {
        setEntries((l) => (l ?? []).filter((x) => x.id !== e.id));
        setDone(ad.removed(user, e.address));
      });
      ((next && buttons.current.get(next.id)) || heading.current)?.focus();
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy(false);
      void load();
    }
  };

  return (
    <section className="page__section" aria-labelledby={`${id}-address`}>
      <h2 id={`${id}-address`} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
        {ad.title}
      </h2>
      {entries !== null && entries.length > 0 && <p className="app-text-secondary">{ad.adminNote}</p>}
      {error && (
        <p role="alert" className="app-text-error">
          {error}
        </p>
      )}
      {loadError ? (
        <p role="alert" className="app-text-error">
          {loadError}
        </p>
      ) : entries === null ? (
        <Loading announce={false}>
          <SkeletonText paragraph lineCount={2} />
        </Loading>
      ) : entries.length === 0 ? (
        <p className="app-text-secondary">{ad.adminNone}</p>
      ) : (
        <TableContainer className="address-access__table app-table">
          <Table aria-label={ad.title} size="lg">
            <TableHead>
              <TableRow>
                <TableHeader>{t.accountSection}</TableHeader>
                <TableHeader className="app-wide-only">{ad.colAddress}</TableHeader>
                <TableHeader className="app-wide-only">{ad.colPeriod}</TableHeader>
                <TableHeader>
                  <span className="cds--visually-hidden">{t.colActions}</span>
                </TableHeader>
              </TableRow>
            </TableHead>
            <TableBody>
              {entries.map((e) => (
                <TableRow key={e.id}>
                  <TableHeader scope="row">
                    <span className="address-access__lines">
                      <span>{breakable(e.account)}</span>
                      {/* Below 42rem the address and the period are lines under the account. */}
                      <span className="address-access__lines app-narrow-only">
                        <span>{breakable(e.address)}</span>
                        <span className="app-text-secondary">{periodText(e.from, e.until)}</span>
                      </span>
                    </span>
                  </TableHeader>
                  <TableCell className="app-wide-only">{breakable(e.address)}</TableCell>
                  <TableCell className="app-wide-only">{periodText(e.from, e.until)}</TableCell>
                  <TableCell>
                    <Button
                      ref={(el: HTMLButtonElement | null) => {
                        if (el) buttons.current.set(e.id, el);
                        else buttons.current.delete(e.id);
                      }}
                      kind="ghost"
                      size="sm"
                      aria-label={ad.removeLabel(user, e.address)}
                      onClick={() => void remove(e)}
                    >
                      {t.remove}
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}
      {speaking && (
        <p role="status" className="app-text-secondary address-access__status">
          {done}
        </p>
      )}
    </section>
  );
}

/**
 * The encryption settings of the only customer group (pklnx/archivum#118):
 * while there is one group the Users page shows no groups (#470), so this
 * section shows the encryption default, the lock and the offline copies as
 * tiles, and Encryption… opens the group's dialog without naming the group.
 */
function GroupEncryptionSection({ group, button, open }: { group: CustomerGroup; button: RefObject<HTMLButtonElement | null>; open: () => void }) {
  const us = usersText();
  const id = useId();
  return (
    <section className="page__section" aria-labelledby={`${id}-encryption`}>
      <h2 id={`${id}-encryption`} className="type-heading-03 app-page-title">
        {encryptionText().title}
      </h2>
      <p className="app-text-secondary">{us.encryptionHelpSingle}</p>
      <SummaryTiles
        items={[
          { label: us.colEncryptionDefault, value: group.encryptionDefault ? us.encryptionDefaultOn : us.encryptionDefaultOff },
          { label: us.colEncryptionLock, value: group.encryptionLocked ? us.encryptionLocked : us.encryptionAllowed },
          { label: us.colOfflineCopies, value: group.noOfflineCopies ? us.offlineBlocked : us.offlineAllowed },
        ]}
      />
      <div>
        <Button ref={button} kind="tertiary" size="md" onClick={open}>
          {us.groupEncryption}
        </Button>
      </div>
    </section>
  );
}

/** The danger confirmations without options: lock, reset 2FA, remove passkeys, remove. */
function ConfirmUser({
  asking,
  returnFocus,
  cancel,
  confirm,
}: {
  asking: NonNullable<Asking>;
  returnFocus: () => HTMLElement | null | undefined;
  cancel: () => void;
  confirm: () => void;
}) {
  const { kind, user } = asking;
  const [heading, text, action] =
    kind === "lock"
      ? [t.lockTitle(user.name), t.lockText, t.lock]
      : kind === "twoFactor"
        ? [t.twoFactorResetTitle(user.name), t.twoFactorResetText, t.twoFactorReset]
        : kind === "passkeys"
          ? [t.removePasskeysTitle(user.name, user.passkeys), t.removePasskeysText, t.removePasskeys]
          : [t.removeUserTitle(user.name), user.auditor ? `${usersText().removeAuditorText(user.name)} ${t.removeUserText}` : t.removeUserText, t.removeUser];
  return (
    <DangerModal
      size="xs"
      modalHeading={heading}
      primaryButtonText={action}
      secondaryButtonText={t.cancel}
      returnFocus={returnFocus}
      onRequestClose={cancel}
      onRequestSubmit={confirm}
    >
      <p>{text}</p>
    </DangerModal>
  );
}

/**
 * Asks before a password reset. Passkeys are removed and API keys revoked
 * by default: after a compromise, a new password alone would not lock the
 * attacker out.
 */
export function ResetPasswordModal({
  user,
  returnFocus,
  cancel,
  confirm,
}: {
  user: ManagedUser;
  returnFocus?: () => HTMLElement | null | undefined;
  cancel: () => void;
  confirm: (removePasskeys: boolean, revokeApiKeys: boolean) => void;
}) {
  const [removePasskeys, setRemovePasskeys] = useState(true);
  const [revokeApiKeys, setRevokeApiKeys] = useState(true);
  const id = useId();
  return (
    <DangerModal
      size="sm"
      modalHeading={t.resetPasswordTitle(user.name)}
      primaryButtonText={t.confirmReset}
      secondaryButtonText={t.cancel}
      returnFocus={returnFocus}
      onRequestClose={cancel}
      onRequestSubmit={() => confirm(user.passkeys > 0 && removePasskeys, revokeApiKeys)}
    >
      <div className="modal-stack">
        <p>{t.resetPasswordText}</p>
        {(user.passkeys > 0 || user.apiKeys > 0) && (
          <div className="checkbox-list">
            {user.passkeys > 0 && (
              <Checkbox
                id={`${id}-passkeys`}
                labelText={t.resetAlsoPasskeys(user.passkeys)}
                checked={removePasskeys}
                onChange={(_, { checked }) => setRemovePasskeys(checked)}
              />
            )}
            {user.apiKeys > 0 && (
              <Checkbox
                id={`${id}-apikeys`}
                labelText={t.resetAlsoApiKeys(user.apiKeys)}
                checked={revokeApiKeys}
                onChange={(_, { checked }) => setRevokeApiKeys(checked)}
              />
            )}
          </div>
        )}
      </div>
    </DangerModal>
  );
}

/**
 * Add user: a name, the admin choice and, while there are two or more
 * customer groups, the group (#470); the server makes the password.
 */
function AddUserModal({
  groups,
  initialGroup,
  cancel,
  added,
}: {
  /** The groups to choose from; empty while there is only one. */
  groups: CustomerGroup[];
  initialGroup: string;
  cancel: () => void;
  added: (g: GeneratedPassword) => void;
}) {
  const us = usersText();
  const [name, setName] = useState("");
  // The role (#393): a user, an admin, or an auditor (never both).
  const [role, setRole] = useState<"user" | "admin" | "auditor">("user");
  const [group, setGroup] = useState(initialGroup);
  const groupField = useRef<HTMLSelectElement>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [tried, setTried] = useState(false);
  const id = useId();
  const field = useRef<HTMLInputElement>(null);

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    // The error first, so the focused field is described by it (pklnx/archivum#213, pklnx/archivum#234).
    flushSync(() => setTried(true));
    if (!name.trim()) {
      field.current?.focus();
      return;
    }
    if (groups.length > 0 && !group) {
      groupField.current?.focus();
      return;
    }
    setBusy(true);
    setError("");
    try {
      added(await userAdminApi.create(name, role === "admin", groups.length > 0 ? Number(group) : undefined, role === "auditor"));
    } catch (err) {
      setError(message(err));
      setBusy(false);
    }
  };

  return (
    <AppModal
      size="sm"
      modalHeading={t.addUser}
      primaryButtonText={t.addUser}
      secondaryButtonText={t.cancel}
      loadingStatus={busy ? "active" : "inactive"}
      loadingDescription={t.addUser}
      loadingIconDescription={t.loading}
      preventCloseOnClickOutside
      onRequestClose={() => {
        if (!busy) cancel();
      }}
      onRequestSubmit={() => void submit()}
    >
      <form className="modal-stack" onSubmit={(e) => void submit(e)} noValidate>
        <TextInput
          id={`${id}-name`}
          ref={field}
          data-modal-primary-focus=""
          labelText={t.userName}
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          required
          invalid={tried && !name.trim()}
          invalidText={t.userNameRequired}
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        {groups.length > 0 && (
          <Select
            id={`${id}-group`}
            ref={groupField}
            labelText={us.colGroup}
            required
            invalid={tried && !group}
            invalidText={us.groupRequired}
            value={group}
            onChange={(e) => setGroup(e.target.value)}
          >
            <SelectItem value="" text={us.chooseGroup} />
            {groups.map((g) => (
              <SelectItem key={g.id} value={String(g.id)} text={g.name} />
            ))}
          </Select>
        )}
        <RadioButtonGroup
          name={`${id}-role`}
          legendText={us.role}
          orientation="vertical"
          valueSelected={role}
          onChange={(v) => setRole(v as typeof role)}
          helperText={role === "auditor" ? us.auditorHelp : undefined}
        >
          <RadioButton id={`${id}-role-user`} value="user" labelText={us.roleMember} />
          <RadioButton id={`${id}-admin`} value="admin" labelText={t.userIsAdmin} />
          <RadioButton id={`${id}-auditor`} value="auditor" labelText={us.roleAuditor} />
        </RadioButtonGroup>
        {error && (
          <p role="alert" className="app-text-error">
            {error}
          </p>
        )}
      </form>
    </AppModal>
  );
}

/**
 * Change group (#470): the new group, and what the move ends. The user's
 * shares with users of the old group end; their accounts move along. An
 * account on its group's message store (#35) cannot leave it: the server
 * answers 409, and the dialog offers Separate storage, which gives each
 * such account its own store, and shows the separation's progress until
 * it has finished; then the group can be changed. While the storage split
 * has not finished, the dialog says so. Other failures close the dialog
 * (failed).
 */
function ChangeGroupModal({
  user,
  groups,
  returnFocus,
  cancel,
  confirm,
  failed,
}: {
  user: ManagedUser;
  groups: CustomerGroup[];
  returnFocus: () => HTMLElement | null | undefined;
  cancel: () => void;
  confirm: (to: CustomerGroup) => Promise<void>;
  failed: (err: unknown) => void;
}) {
  const us = usersText();
  const others = groups.filter((g) => g.id !== user.group.id);
  const [to, setTo] = useState(others.length === 1 ? String(others[0]!.id) : "");
  const [tried, setTried] = useState(false);
  const [busy, setBusy] = useState(false);
  /** Why the server refused the move: the accounts share their group's store, or the split has not finished. */
  const [blocked, setBlocked] = useState<"separate" | "split" | null>(null);
  /** The open separations of the user's accounts; null while none runs. */
  const [separating, setSeparating] = useState<Separation[] | null>(null);
  const [separated, setSeparated] = useState(false);
  const id = useId();
  const field = useRef<HTMLSelectElement>(null);
  const name = user.name;
  const fail = useRef(failed);
  useLayoutEffect(() => {
    fail.current = failed;
  });

  // A separation started earlier (here or on the command line) shows its progress at once.
  useEffect(() => {
    const ctl = new AbortController();
    userAdminApi.separations(name, ctl.signal).then(
      (open) => {
        if (open.length > 0) setSeparating(open);
      },
      () => {}, // the dialog works without it; a move still answers 409
    );
    return () => ctl.abort();
  }, [name]);

  const running = separating !== null;
  // While a separation runs, its progress is read every 3 seconds; when no
  // separation of the user's accounts is open any more, it has finished.
  useEffect(() => {
    if (!running) return;
    let stopped = false;
    const timer = setInterval(() => {
      userAdminApi.separations(name).then(
        (open) => {
          if (stopped) return;
          if (open.length > 0) {
            setSeparating(open);
            return;
          }
          setSeparating(null);
          setSeparated(true);
        },
        (err: unknown) => {
          if (!stopped) fail.current(err);
        },
      );
    }, 3000);
    return () => {
      stopped = true;
      clearInterval(timer);
    };
  }, [running, name]);

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy || running) return;
    // The error first, so the focused field is described by it (pklnx/archivum#213, pklnx/archivum#234).
    flushSync(() => setTried(true));
    const chosen = others.find((g) => String(g.id) === to);
    if (!chosen) {
      field.current?.focus();
      return;
    }
    setBusy(true);
    try {
      await confirm(chosen);
    } catch (err) {
      setBusy(false);
      const code = err instanceof ApiError && err.status === 409 ? err.body.code : undefined;
      if (code === "separate_storage" || code === "storage_split_pending") {
        setSeparated(false);
        setBlocked(code === "separate_storage" ? "separate" : "split");
        return;
      }
      failed(err);
    }
  };

  const separate = async () => {
    setBusy(true);
    try {
      await userAdminApi.separateStorage(name);
      const open = await userAdminApi.separations(name);
      setBlocked(null);
      if (open.length > 0) setSeparating(open);
      else setSeparated(true);
    } catch (err) {
      failed(err);
      return;
    }
    setBusy(false);
  };

  const examined = separating?.reduce((n, s) => n + s.examined, 0) ?? 0;
  const moved = separating?.reduce((n, s) => n + s.moves + s.copies, 0) ?? 0;
  return (
    <AppModal
      size="sm"
      modalHeading={us.changeGroupTitle(user.name)}
      primaryButtonText={us.changeGroup}
      secondaryButtonText={t.cancel}
      primaryButtonDisabled={busy || running}
      returnFocus={returnFocus}
      onRequestClose={cancel}
      onRequestSubmit={() => void submit()}
    >
      <form className="modal-stack" onSubmit={(e) => void submit(e)} noValidate>
        <p>{us.changeGroupText(user.name, user.group.name, user.auditor)}</p>
        <Select
          id={`${id}-group`}
          ref={field}
          data-modal-primary-focus=""
          labelText={us.newGroup}
          required
          invalid={tried && !to}
          invalidText={us.groupRequired}
          value={to}
          onChange={(e) => setTo(e.target.value)}
        >
          <SelectItem value="" text={us.chooseGroup} />
          {others.map((g) => (
            <SelectItem key={g.id} value={String(g.id)} text={g.name} />
          ))}
        </Select>
        {blocked === "separate" && !running && (
          <div className="modal-stack">
            <InlineNotification kind="warning" lowContrast hideCloseButton statusIconDescription={t.carbon.status.warning} title={us.separateTitle} subtitle={us.separateText(user.name)} />
            <div>
              <Button kind="tertiary" size="md" disabled={busy} onClick={() => void separate()}>
                {us.separateStorage}
              </Button>
            </div>
          </div>
        )}
        {blocked === "split" && (
          <InlineNotification kind="info" lowContrast hideCloseButton statusIconDescription={t.carbon.status.info} title={us.splitPendingTitle} subtitle={us.splitPendingText(user.name)} />
        )}
        {running && (
          <div className="purge-progress">
            <p role="status">{us.separating}</p>
            {/* No helperText: Carbon would add an English "Loading" for screen readers. */}
            <ProgressBar size="small" hideLabel label={us.separating} />
            <p className="app-text-secondary">{us.separationProgress(formatCount(examined), formatCount(moved))}</p>
          </div>
        )}
        {separated && !running && (
          <InlineNotification kind="success" lowContrast hideCloseButton statusIconDescription={t.carbon.status.success} title={us.separatedTitle} subtitle={us.separatedText} />
        )}
      </form>
    </AppModal>
  );
}

/**
 * The customer groups under the users table (#470), with Add group and a
 * menu per group: Rename, and Remove while the group has no users. The
 * Deduplication column shows each group's setting (#35): on or off, or
 * waiting for the choice of a group that had accounts before it existed.
 */
function GroupsSection({
  groups,
  heading,
  add,
  menu,
}: {
  groups: CustomerGroup[];
  heading: RefObject<HTMLHeadingElement | null>;
  add: () => void;
  menu: (g: CustomerGroup) => ReactNode;
}) {
  const us = usersText();
  const s = settingsText();
  const id = useId();
  return (
    <section className="page__section" aria-labelledby={`${id}-groups`}>
      <div className="app-section-head">
        <h2 id={`${id}-groups`} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
          {us.groupsTitle}
        </h2>
        <Button kind="tertiary" size="md" renderIcon={Add} onClick={add}>
          {us.addGroup}
        </Button>
      </div>
      <p className="app-text-secondary">
        {us.groupsHelp} {us.groupHasUsers} {us.quotaHelp} {us.deduplicateHelp} {us.encryptionHelp}
        {groups.some((g) => g.waiting) && ` ${us.waitingHelp}`}
      </p>
      <TableContainer className="users-table app-table groups-table">
        <Table aria-label={us.groupsTitle} size="lg" overflowMenuOnHover={false}>
          <TableHead>
            <TableRow>
              <TableHeader>{t.colName}</TableHeader>
              <TableHeader>{us.colUsers}</TableHeader>
              <TableHeader>{t.colAccounts}</TableHeader>
              <TableHeader className="app-wide-only">{us.colDeduplicate}</TableHeader>
              <TableHeader className="app-wide-only">{us.colEncryptionDefault}</TableHeader>
              <TableHeader className="app-wide-only">{us.colEncryptionLock}</TableHeader>
              <TableHeader className="app-wide-only">{us.colOfflineCopies}</TableHeader>
              <TableHeader className="app-wide-only">{us.colQuota}</TableHeader>
              <TableHeader className="app-wide-only">{s.created}</TableHeader>
              <TableHeader>
                <span className="cds--visually-hidden">{t.colActions}</span>
              </TableHeader>
            </TableRow>
          </TableHead>
          <TableBody>
            {groups.map((g) => (
              <TableRow key={g.id}>
                <TableHeader scope="row">
                  <span className="users-table__name">{g.name}</span>
                </TableHeader>
                <TableCell className="app-tabular">{g.users}</TableCell>
                <TableCell className="app-tabular">{g.accounts}</TableCell>
                <TableCell className="app-wide-only">{g.waiting || g.deduplicate === null ? us.deduplicateWaiting : g.deduplicate ? us.deduplicateOn : us.deduplicateOff}</TableCell>
                <TableCell className="app-wide-only">{g.encryptionDefault ? us.encryptionDefaultOn : us.encryptionDefaultOff}</TableCell>
                <TableCell className="app-wide-only">{g.encryptionLocked ? us.encryptionLocked : us.encryptionAllowed}</TableCell>
                <TableCell className="app-wide-only">{g.noOfflineCopies ? us.offlineBlocked : us.offlineAllowed}</TableCell>
                <TableCell className="app-wide-only app-tabular">{g.quotaBytes === null ? us.noQuota : storageSize(g.quotaBytes)}</TableCell>
                <TableCell className="app-wide-only">{shortDate(g.createdAt)}</TableCell>
                <TableCell className="cds--table-column-menu">{menu(g)}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </TableContainer>
    </section>
  );
}

/**
 * A group's content encryption (pklnx/archivum#111; maintainer decision 1 on
 * #22): the default for new accounts, the lock on switching off and "no
 * offline copies" (pklnx/archivum#247), each a checkbox with what it does and
 * does not do. Save sends each changed setting on its own (the API takes one
 * field per request); a refusal (encryption at rest off for the default) shows
 * in the Modal. single: the only group (pklnx/archivum#118), whose name the
 * Users page does not show: the heading and the help texts then do not name
 * the group.
 */
export function GroupEncryptionModal({
  group,
  single = false,
  returnFocus,
  cancel,
  saved,
  changed,
}: {
  group: CustomerGroup;
  single?: boolean;
  returnFocus: () => HTMLElement | null | undefined;
  cancel: () => void;
  saved: () => Promise<void>;
  /** A setting was saved but a later one was refused: reload the table. */
  changed: () => void;
}) {
  const us = usersText();
  const id = useId();
  const [def, setDef] = useState(group.encryptionDefault === true);
  const [lock, setLock] = useState(group.encryptionLocked === true);
  const [noOffline, setNoOffline] = useState(group.noOfflineCopies === true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // What the server holds: updated after each request that succeeded, so a
  // second Save after a partial failure sends only what is still open.
  const stored = useRef({ def: group.encryptionDefault === true, lock: group.encryptionLocked === true, noOffline: group.noOfflineCopies === true });

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    setBusy(true);
    setError("");
    let sent = false;
    try {
      if (def !== stored.current.def) {
        await groupsApi.setEncryption(group.id, "encryptionDefault", def);
        stored.current.def = def;
        sent = true;
      }
      if (lock !== stored.current.lock) {
        await groupsApi.setEncryption(group.id, "encryptionLocked", lock);
        stored.current.lock = lock;
        sent = true;
      }
      if (noOffline !== stored.current.noOffline) {
        await groupsApi.setEncryption(group.id, "noOfflineCopies", noOffline);
        stored.current.noOffline = noOffline;
        sent = true;
      }
      await saved();
    } catch (err) {
      setError(err instanceof ApiError && err.body.code === "encryption_at_rest_off" ? us.encryptionAtRestOff : message(err));
      setBusy(false);
      // One setting is saved: the table shows it while the dialog stays open.
      if (sent) changed();
    }
  };

  return (
    <AppModal
      size="sm"
      modalHeading={single ? us.encryptionSingleTitle : us.groupEncryptionTitle(group.name)}
      primaryButtonText={t.save}
      secondaryButtonText={t.cancel}
      loadingStatus={busy ? "active" : "inactive"}
      loadingDescription={t.save}
      loadingIconDescription={t.loading}
      preventCloseOnClickOutside
      returnFocus={returnFocus}
      onRequestClose={() => {
        if (!busy) cancel();
      }}
      onRequestSubmit={() => void submit()}
    >
      <form className="modal-stack" onSubmit={(e) => void submit(e)} noValidate>
        <Checkbox
          id={`${id}-default`}
          data-modal-primary-focus=""
          labelText={us.encryptionDefaultLabel}
          helperText={us.encryptionDefaultHelp}
          checked={def}
          onChange={(_, { checked }) => setDef(checked)}
        />
        <Checkbox
          id={`${id}-lock`}
          labelText={us.encryptionLockLabel}
          helperText={single ? us.encryptionLockHelpSingle : us.encryptionLockHelp}
          checked={lock}
          onChange={(_, { checked }) => setLock(checked)}
        />
        <Checkbox
          id={`${id}-offline`}
          labelText={us.noOfflineCopiesLabel}
          helperText={single ? us.noOfflineCopiesHelpSingle : us.noOfflineCopiesHelp}
          checked={noOffline}
          onChange={(_, { checked }) => setNoOffline(checked)}
        />
        {error && (
          <p role="alert" className="app-text-error">
            {error}
          </p>
        )}
        <HiddenSubmit />
      </form>
    </AppModal>
  );
}

/**
 * Add group, or rename one: the name, and for a new group its deduplication
 * setting (#35, off by default); the server's refusal (a taken name) shows
 * in the Modal.
 */
function GroupNameModal({
  group,
  cancel,
  save,
}: {
  group: CustomerGroup | null;
  cancel: () => void;
  save: (name: string, deduplicate: boolean) => Promise<void>;
}) {
  const us = usersText();
  const [name, setName] = useState(group?.name ?? "");
  const [deduplicate, setDeduplicate] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [tried, setTried] = useState(false);
  const id = useId();
  const field = useRef<HTMLInputElement>(null);
  const title = group ? us.renameGroupTitle(group.name) : us.addGroup;
  const action = group ? us.renameGroup : us.addGroup;

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    // The error first, so the focused field is described by it (pklnx/archivum#213, pklnx/archivum#234).
    flushSync(() => setTried(true));
    if (!name.trim()) {
      field.current?.focus();
      return;
    }
    setBusy(true);
    setError("");
    try {
      await save(name.trim(), deduplicate);
    } catch (err) {
      setError(message(err));
      setBusy(false);
    }
  };

  return (
    <AppModal
      size="sm"
      modalHeading={title}
      primaryButtonText={action}
      secondaryButtonText={t.cancel}
      loadingStatus={busy ? "active" : "inactive"}
      loadingDescription={action}
      loadingIconDescription={t.loading}
      preventCloseOnClickOutside
      onRequestClose={() => {
        if (!busy) cancel();
      }}
      onRequestSubmit={() => void submit()}
    >
      <form className="modal-stack" onSubmit={(e) => void submit(e)} noValidate>
        <TextInput
          id={`${id}-name`}
          ref={field}
          data-modal-primary-focus=""
          labelText={us.groupName}
          autoComplete="off"
          required
          maxLength={100}
          invalid={tried && !name.trim()}
          invalidText={us.groupNameRequired}
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        {!group && (
          <Checkbox
            id={`${id}-deduplicate`}
            labelText={us.deduplicateLabel}
            helperText={us.deduplicateFixed}
            checked={deduplicate}
            onChange={(_, { checked }) => setDeduplicate(checked)}
          />
        )}
        {error && (
          <p role="alert" className="app-text-error">
            {error}
          </p>
        )}
      </form>
    </AppModal>
  );
}

/** Shows a generated password once, with a copy button. */
export function GeneratedPanel({ value, done }: { value: GeneratedPassword; done: () => void }) {
  return (
    <Tile role="status" className="generated">
      <p className="generated__title">{t.generatedFor(value.name)}</p>
      <CodeSnippet
        type="single"
        className="generated__code"
        aria-label={t.carbon.copy}
        copyButtonDescription={t.carbon.copy}
        feedback={t.carbon.copied}
      >
        {value.password}
      </CodeSnippet>
      <p>{t.generatedHint}</p>
      <div>
        <Button kind="tertiary" size="md" onClick={done}>
          {t.done}
        </Button>
      </div>
    </Tile>
  );
}
