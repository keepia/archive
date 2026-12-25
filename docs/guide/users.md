# Users

Everyone who uses the web UI has their own login. Each user sees only their
own accounts, the accounts other users [shared](#shared-accounts) with them,
and the mail found in them; see [Security](../reference/security.md#login). In
the hosted instance the admin is the operator: the operator creates your
login and manages users; you manage your own profile, accounts and shares.
In a shared instance every user belongs to one [customer group](#customer-groups),
and shares stay inside it. A tax advisor or tax auditor gets an
[auditor login](#auditor-access), which reads only what an owner grants it.

## The first admin

The first user of an instance is an admin. It comes from one of two ways:

- **The setup link.** A new instance started from configuration waits for
  its first admin: the operator sends the link
  `https://archive.example.com/#setup=…` once (see
  [Start from configuration](./getting-started.md#start-from-configuration)).
  Whoever opens it chooses the admin's user name and password and is logged
  in. The link works once, only while no user exists, and for 7 days; after
  that, or once it was used, it shows that the instance is set up, or that
  the link has expired, and offers the login page. The audit log records the
  setup as `user.setup`.

  ![The setup link's page: user name, password and its repetition](../public/screenshots/setup.png)

- **The command line.** The operator creates the admin when the instance is
  set up:

  ```sh
  ./archivum user add admin --admin
  ```

  This also completes the setup: a setup link set afterwards never works.

Administrators must set up two-factor authentication (TOTP) at their first
web login, right after the setup link or after choosing their own password. Admins cannot turn it off.
Another admin, or `./archivum user reset-2fa NAME` on the command line, can reset
it; the admin then sets it up again at the next login.

This first user also gets all accounts that were added before any user
existed.

## Adding users

Admins (the operator) open **Users** in the navigation and click **Add
user**. In the dialog they enter a name (lowercase letters, digits, `.`,
`-`, `_`) and choose the role: **User**, **Admin** or **Auditor** (see
[Auditor access](#auditor-access)). While there are two or more
[customer groups](#customer-groups), they also choose the user's group, for
every role; with a group filter set, that group is chosen already.

![Users page](../public/screenshots/users.png)

The server generates a password such as `k7mq2-x9tbr-4hdne-p3wza` and shows
it **once**. Hand it over safely. At the first login the user must choose
their own password before they can do anything else.

On the command line, `./archivum user add NAME` asks for a password instead, and
`./archivum user reset-password NAME` generates one like the web UI does. While
several [customer groups](#customer-groups) exist, a new user needs one:
`./archivum user add NAME --group GROUP`, or `group` in
[`POST /api/users`](../reference/api.md#users-and-profile).

## Customer groups

One shared instance can serve several customers, for example a tax office
and a coaching business. Every user belongs to exactly one customer group,
and every account to its owner's group. An instance starts with one group,
`Default`, which holds every user; while it is the only one, nothing changes
for anyone, except that admins find the
[encryption default and lock](#encryption-default-and-lock) in an
**Encryption** section of the users page. An individual instance stays at
that one group.

- Users share accounts only with users of their own group. Asked for a name
  that is not in their group, the server gives one answer, whether the name
  exists in another group or not, so no customer learns another customer's
  user names.
- Users who are not admins never see group names, other members or names of
  other groups. Admins (the operator) see every group's users and their audit
  log.
- User names are unique across the whole instance, because login is by name.
  Prefix them per customer, for example `meier.anna`.
- Moving a user to another group (**Change group** in the user's menu, or
  `./archivum user set-group NAME GROUP`) moves their accounts with them and ends
  every share that would cross groups: the user's accounts shared with users
  of the old group and old-group accounts shared with the user. The dialog
  says so before; afterwards the page says how many shares ended, the command
  prints them, and the audit log records them (`user.group_change`). Admins
  change their own group on the command line or through another admin.
- Handing an account to a user of another group needs
  `./archivum account move NAME --to USER --other-group`, and ends all of the
  account's shares.
- An account leaves its group (with its owner or on its own) only while it
  has a message store of its own that shares nothing with another store; see
  [Deduplication](#deduplication). An account of a group that deduplicates,
  or that waits for its choice, stays: the move is refused and changes
  nothing.
- A group without users can be removed; the last group cannot, nor a group
  that a [legal hold](./retention.md#holds-per-customer-group) names. A legal
  hold on a group also keeps its users with accounts in it until the hold is
  released.

While there is one group, the users page shows no groups: its only addition
is the **Encryption** section under the users table
([Encryption default and lock](#encryption-default-and-lock)). The operator
creates the second group on the command line:

```sh
./archivum group add "Steuerbüro Meier"            # deduplication off
./archivum group add "Coaching Weber" --deduplicate
./archivum user add meier.anna --group "Steuerbüro Meier"
./archivum user set-group jo "Steuerbüro Meier"
./archivum group list
```

With two or more groups, the users page has a **Group** column, a group
filter above the table and **Change group** in each user's menu, and a
user's page shows the group. Under the table, **Groups** lists every group
with its users, accounts, deduplication setting, storage quota and
[encryption default and lock](#encryption-default-and-lock); **Add group**
adds one, with its deduplication setting, and each group's menu has
**Rename**, **Encryption…** and **Remove**, which stays off while the group
has users. The **Groups** table takes the place of the one-group
**Encryption** section.

![The customer groups under the users table](../public/screenshots/user-groups.png)

### Deduplication

Each group decides once whether its accounts share one copy of a message
they all archived:

- **Off** (the default): every account of the group has a message store of
  its own. A message that two accounts archive is stored twice, a database
  row and a file in each store, and counts twice towards the group's storage.
- **On** (`./archivum group add NAME --deduplicate`, or **Deduplicate messages
  within the group** in **Add group**): the group's accounts share one
  store, so a message that several of them archive is stored once.

![Add group, with the deduplication setting off](../public/screenshots/user-group-add.png)

Either way, nothing is shared between groups: mail is stored per account or
per group, never in a row or file of another group. Messages archived before
the upgrade to message stores that accounts of several groups hold are
copied by the [storage split](../guide/operations.md#storage-after-the-split),
a background job the upgrade starts.

The setting can still change before the group's first account, with
`./archivum group set-deduplicate NAME on|off` or the API. When the first account
enters the group (created for one of its users, moved in with a user, or
handed over), the setting is fixed for good, also after all accounts have
left; the command line, the API, the web UI and the database all refuse a
change then. `./archivum group list` shows the setting, with `(fixed)` once it is.

#### Waiting groups

Groups that already had accounts when message stores were introduced are
**waiting** (`group list`: `waiting`; the groups table: **Waiting for a
choice**, as for "Lindqvist Design" in the [groups table](#customer-groups) above): their accounts keep sharing one store, so inside the group
nothing changes, and new accounts join that store. `./archivum status` and the
log of `serve` (at start and every 24 hours) name every waiting group. The
operator chooses for each on the command line; the choice is fixed when
made:

```sh
./archivum group set-deduplicate "Steuerbüro Meier" on    # keep one shared copy
./archivum group set-deduplicate "Steuerbüro Meier" off   # only prints the estimate
./archivum group set-deduplicate "Steuerbüro Meier" off --yes
```

- **on**: the accounts keep sharing their store. Nothing else changes.
- **off** without `--yes` prints what it would cost and changes nothing: the
  group's accounts, the messages several of them hold, and the copies and
  bytes the split would write.
- **off --yes**: a background job gives every account of the group a store
  of its own, then the storage split copies each message several of them
  hold, so that each account has its own copy; the account that archived it
  first keeps the original. Messages one account holds stay where they are.
  `./archivum status` shows the progress. The group's storage figure rises by the
  copies (see [Storage after the split](./operations.md#storage-after-the-split)).

Groups without accounts at the upgrade are off and can still be changed.
Accounts without an owner each have a store of their own.

#### Separate storage

An account on its group's store (a group that deduplicates or waits) cannot
leave the group, and neither can an account whose store still shares a
message row with another store, as one archived before the upgrade can until
the split has run: the move is refused (`./archivum user set-group`,
`./archivum account move --other-group`, **Change group**) and changes nothing.

To move such a user, separate their storage first, then move them:

```sh
./archivum user separate anna          # or: ./archivum account separate info
./archivum status                      # wait until the separation is gone
./archivum user set-group anna "Steuerbüro Meier"
```

`user separate` (or `POST /api/users/{name}/separate-storage`) gives each of
the user's accounts on the group store a store of its own; new mail goes
there at once. A background job then moves each message only that account
holds into its store, keeping its archive number, and copies each message
it shares with other accounts of the group. No message is deleted: a moved
message's old file is removed after `ARCHIVUM_RETENTION_FILE_GRACE`,
and a message with an open deletion run or attachment extraction waits for
it. The move is refused until the separation has finished.

In the web UI, **Change group** shows the refusal with a **Separate
storage** button, which does the same as `user separate`, and then the
separation's progress (messages examined, moved or copied) until it has
finished; then **Change group** moves the user. A separation started on the
command line shows there too. While the storage split has not finished,
the dialog says so instead.

### Encryption default and lock

Each customer group has three settings for the
[encryption](./accounts.md#encryption) of its accounts' mail in the
database, all off at first:

- **Encrypt new accounts** (the default): accounts created from then on for
  the group's users start encrypted, on a message store of their own, with
  nothing to convert. Existing accounts keep their state, and so do
  accounts without an owner (they have no group) and accounts adopted or
  moved into the group later. It needs encryption at rest on, and
  `./archivum encryption disable` refuses while a group's default is on.
- **Do not allow switching encryption off** (the lock): the owners of the
  group's accounts cannot switch encryption off, in the web UI or the API,
  and neither can the operator with `./archivum account encrypt NAME off`. The
  lock switches no account on, and a switch off that already runs
  finishes (`./archivum group set-encryption` names those accounts).
- **No offline copies**: apps on a device cannot keep a copy of the group's
  encrypted accounts, also while encryption is being switched on or off.
  Copies that exist are deleted at the device's next check. Reading online
  stays possible.

Admins set them on the users page. With one group, the **Encryption**
section under the users table shows the three settings, and **Encryption…**
opens the dialog; neither names the group.

![The Encryption section of an instance with one group](../public/screenshots/user-encryption-single.png)

With two or more groups, the **Groups** table shows them in the columns
**New accounts** (*Encrypted* or *Not encrypted*), **Switching encryption
off** (*Locked* or *Allowed*) and **Offline copies of encrypted accounts**
(*Allowed* or *Not allowed*), and **Encryption…** in a group's menu opens
the same dialog. The operator sets them on the command line:

```sh
./archivum group set-encryption "Steuerbüro Meier" --default on --lock on
./archivum group set-encryption "Steuerbüro Meier" --no-offline-copies on
./archivum group list
```

![The encryption dialog of a group](../public/screenshots/user-group-encryption.png)

Each change is recorded in the audit log as `group.encryption`, with the
setting and its old and new value.

### Storage quota of a group

The operator can limit how much a group stores, in message bytes, each
stored copy counted once (see [Deduplication](#deduplication)): on the [Storage page](./web-ui.md#storage) with
**Edit quota**, which shows each group's usage and state, or on the command
line:

```sh
./archivum group set-quota "Steuerbüro Meier" 50GiB
./archivum group set-quota "Steuerbüro Meier" none
./archivum group list
```

`group list` shows each group's quota, the storage it uses and its state
(`ok`, `warn`, `full`, `overflow`); the **Groups** section of the users page
shows each group's quota too. A group quota is never above the instance's
(`ARCHIVUM_STORAGE_QUOTA`); the change is recorded in the audit log as
`group.quota`. When a group is full, its syncs, fills and imports pause, and
from the overflow on its journal mail is deferred; its users can still read
and search everything, and see a banner that new mail is not archived, but
not the group's usage or quota. While the instance has only one group, the
Storage page offers no quota editing; a quota that group has from the command
line shows on the instance's bar. See
[Storage and quotas](./operations.md#storage-and-quotas).

Groups separate customers logically, inside one database and one archive
directory (see [Security](../reference/security.md#login)). A customer who needs
physical separation gets an individual instance.

## Managing users

The users page is a table with each user's role, its customer group (with
two or more), state, sign-in (2FA, passkeys, API keys), accounts and last
login. On a phone the table shows
the name, the state and the menu; role and last login are in a second line
under the name.

The name opens the **user's page**: the role and state, a row of tiles
(accounts, last login, two-factor authentication, passkeys, when the user
was created, and the customer group with two or more), the user's [API keys](#api-keys),
their [devices](#devices) and **Accounts**: the accounts the user owns, removed ones too, with their
[encryption](./accounts.md#encryption) state, and **Switch on…** for an
account that is off. Only the owner switches encryption off. The page has
its own address, so Back, reload and bookmarks work.

![A user's page](../public/screenshots/user-detail.png)

![The Accounts section of a user's page](../public/screenshots/user-accounts.png)

For every other user, the menu (⋮) at the end of the row and the menu on
the user's page offer the actions below; the user's page also has **Reset
password** as a button. Actions that delete or lock out ask in a dialog
first. Admins can:

- **Reset 2FA:** only shown while the user has 2FA on. Turns it off, logs
  the user out everywhere and signs out their [devices](#devices). Admins, and everyone when 2FA is required, set it
  up again at the next login.
- **Reset password:** generates a new password, shown once. The user is
  logged out everywhere, their [devices](#devices) are signed out, and they
  must change it at the next login. Their passkeys
  are removed and their [API keys](#api-keys) revoked too, unless you untick
  the boxes: after a break-in, a new password alone would not lock the
  intruder out.
- **Remove passkeys:** removes all passkeys of the user, logs them out
  everywhere and signs out their devices, for example after a lost phone.
- **API keys:** the user's page lists their keys; **Revoke** stops one at
  once, after asking. This also works for your own keys, on your own page.
- **Access by address:** the user's page lists the journal mail the user
  reads [by address](#access-by-address): the account as `owner/name`, the
  address and the period. **Remove** ends an entry at once; only the
  account's owner gives one.
- **Devices:** the user's page lists their [devices](#devices); **Revoke**
  signs one out, **Revoke all** signs out every device, both after asking.
  Your own devices are on the Devices tab of your profile.
- **Lock / Unlock:** a locked user is logged out at once and cannot log in;
  their API keys and devices stop working until they are unlocked. The SMTP secrets and
  Exchange Online journal addresses of smtp accounts the user owns keep
  working, so that journaling goes on: if any are usable, the page says how
  many of each, with a link to **SMTP secrets and journal addresses** below
  the users table, where you can revoke them.
- **Make admin / Remove admin:** not for auditors, whose role never changes.
- **Change group:** with two or more [customer groups](#customer-groups);
  ends the shares, [auditor grants](#auditor-access) and
  [access by address](#access-by-address) that would cross groups. The
  page then says how many of each ended.
- **Remove:** only for users without accounts. A user who still owns accounts
  (also removed ones) must hand them over first, on the command line:
  `./archivum account move NAME --user OLD --to NEW`. Removed from the user's page,
  the list takes its place. The shares of other users' accounts
  with the removed user end; a new user with the same name gets none of them.
  Removing an auditor ends its grants first, as the dialog says; the page
  then names them, and they stay in their owners' lists as history.
  The user's own tags and notes are deleted.

**SMTP secrets and journal addresses** below the users table lists the
secrets mail servers log in with and the
[journal addresses](./journaling.md#exchange-online) Exchange Online
delivers to, of every smtp account (only while there are any): account,
owner, user name, kind (*secret* or *journal address*), the last four
characters (`mas_…x7qm`, `journal-…q7rz`), state, until when it is valid and
last use, with **Revoke** for each that still works. Only the account's
owner creates new ones, on the account's page
([SMTP secrets](./accounts.md#the-account-s-page)); here an admin can end any of
them, for example after locking their owner.

![SMTP secrets and journal addresses on the Users page](../public/screenshots/user-smtp-secrets.png)

A user whose accounts keep failing to sync is marked with the number of
those accounts, so you can tell them.

The last admin who can log in can be neither locked, removed nor demoted.
Admins cannot change their own login on this page: their own row has no
menu, and their own user's page has no actions but **Revoke** for their API
keys and a link to their profile. They use their profile, or another admin
does it.

Admins manage logins and never see other users' mail, unless an owner
shared an account with them. They do see the [audit log](./audit-log.md) of
every user on the **Log** page: searches with their text, which messages
were opened, account names, IP addresses and browsers. Tell your users
before they use the archive. Every user sees their own entries there too;
the command-line entries are visible to admins, and to another user only
when an entry concerns them (see [The Log page](./audit-log.md#the-log-page)).

The web UI shows the operator no other user's mail either, but the operator
runs the server and the database and can technically read the stored mail
(see [What is protected how](../reference/security.md#what-is-protected-how)).

## Your profile

The profile icon in the header (on phones and touch screens: the person
icon, then **Profile**), or **Profile** in the navigation opens your
profile. It has four tabs, and for admins a fifth:

- **Display:** the [language and formats](./web-ui.md#appearance-and-language)
  of the web UI.
- **Sign-in & security:** your password, [2FA](#two-factor-authentication)
  and [passkeys](#passkeys).
- **API keys:** [keys for scripts](#api-keys).
- **Devices:** the [apps signed in through the browser](#devices).
- **Notifications** (admins, when the operator set up a mail relay): your
  address for [alert mail](./email-alerts.md).

To change your password you need the current one. Other browsers are logged
out and your [devices](#devices) signed out; the browser you use stays
logged in.

![Profile page, tab Display](../public/screenshots/profile.png)

![Profile page, tab Sign-in & security](../public/screenshots/profile-security.png)

Wrong current passwords count like failed logins: after 5 within 15 minutes,
you have to wait.

## Two-factor authentication

In your profile, on the **Sign-in & security** tab, a tag shows whether 2FA
is on. **Set up authenticator app** shows a QR code. Scan it with an
authenticator app (for example Aegis, 2FAS or Google Authenticator) or type
the key below it (the copy button copies it), then enter the 6-digit code
from the app and click **Enable two-factor authentication**.

You then get 10 recovery codes, shown **once**, in a dialog that only
**I have saved the codes** closes. Keep them somewhere safe: each one
replaces a code from the app a single time, for example when the phone is
lost. **Download PDF** and **Download .txt** save them with your user name,
the server address and the date, to print or to keep offline or in a
password manager. The browser makes the file from the codes on screen; the
server does not send them again.

Users who are not admins can generate new codes in their profile with a
code from the app (**Generate new recovery codes**), and download them the
same way. The old codes stop working, so throw away the old sheet.

From then on, the login asks for a code after the password. A code works
only once and only for about 30 seconds before or after its time. After 3
wrong codes, the login starts again with the password.

Users who are not admins can turn 2FA off in their profile with their
password and a code, unless the operator requires it for everyone
(`ARCHIVUM_REQUIRE_2FA=true`, see
[Configuration](../reference/configuration.md)).

If you lose both the app and the recovery codes, an admin resets your 2FA.

## Passkeys

A passkey signs you in with Face ID, Touch ID, Windows Hello or a security
key, without password and code. It works only at the instance's address,
which the operator sets as `ARCHIVUM_PUBLIC_URL` (see
[Configuration](../reference/configuration.md)), over HTTPS or on `localhost`.

On the **Sign-in & security** tab, click **Add passkey**. In the dialog,
enter a name for the passkey (like *iPhone*), your password and, if you use
2FA, a code, then click **Add passkey** and confirm on your device. You can
have up to 10 passkeys; the table lists them with their last use.

At the login, click **Sign in with a passkey**, or pick the passkey in the
user name field when the browser offers it.

**Remove** in your profile deletes a passkey, after asking, and logs out
your other devices. Your password keeps working; admins must still keep TOTP
set up.

The passkey itself stays on your device or in your password manager. Chrome
and Safari are told to forget it; Firefox and some password managers keep
offering it, and signing in with it then says it is not registered. Delete
it there too (in Firefox: Settings, Privacy & Security, Passkeys; on a Mac:
the Passwords app).

## Shared accounts

The owner of an account can let another user read it: search, open and
download its mail. Managing, syncing and removing the account, retention
and legal holds stay with the owner. Only the owner shares, also among
admins, one account with one user at a time, by the user's exact name, and
only with a user of their own [customer group](#customer-groups). smtp
(journal) accounts cannot be shared; their owner gives [access by
address](#access-by-address) instead.

- The shared user sees the account as `owner/name` (for example
  `anna/info`), with its folders, their counts and when each was last
  synced and reconciled, and the tag *Sign-in needed* when the owner has to
  [sign in again](./accounts.md#sign-in-with-microsoft-or-google) with
  Microsoft or Google (the API also gives them how the account signs in
  and with which provider). They do not see its server, login, sync
  errors, sync health or the other users it is shared with, and only the
  owner can reconnect it.
- A message in several accounts shows the shared user only the locations
  of accounts they may see. A message the owner has only in an account that
  is not shared stays hidden.
- Ending the share takes effect on the user's next request. A removed
  account keeps its shares (they can be ended, not added); deleting it
  completely ends them. `./archivum account move` keeps the shares; the new owner's
  own share ends, and the old owner keeps no access unless the new owner
  shares it. Moving the account or one of its users into another group ends
  the shares that would cross groups.
- Every read of shared mail is in the [audit log](./audit-log.md#shared-accounts),
  and the owner sees it in their Log with the reader's name and whether a
  session or an API key read it, without the reader's IP address, browser
  or key name.

The owner shares on the account's page, in its section **Shared with**: the
user's exact name, then **Share**; **Remove** ends a share (see
[The account's page](./accounts.md#the-account-s-page)). The shared user finds
the account under **Shared with you** on the Accounts page and, with its
owner's name (`info · anna`), in the folder column, in search and in
conversations. The owner's Log names the reader in the **Who** column and
says, for example, "jo's search showed 2 messages of info", without the
reader's search terms unless the search named the account.

Sharing is done with `PUT` and `DELETE /api/accounts/{name}/shares/{user}`
(see the [JSON API](../reference/api.md#shared-accounts)).

## Access by address

The owner of an smtp (journal) account can let users of their customer group
read the journal mail of given addresses, for example each employee their
own address. An entry names a user, one address and a period: a first day
and, optionally, a last day. Days are counted in UTC, and the last day is
included: an entry from 2026-03-01 to 2026-03-31 opens the mail received
from 1 March 00:00 UTC to the end of 31 March (UTC).

- **What it opens.** The messages of the account whose envelope names the
  address as sender or as a recipient (Bcc included) and that the archive
  received inside the period: the time the archive received the copy, not
  the Date header. A copy delivered again with the same content counts from
  its first delivery. Addresses are compared whole and without regard to
  case: `anna+news@example.com` is another address than `anna@example.com`.
  What the envelope of each kind of journaling names is in
  [Journaling, What an address covers](./journaling.md#what-an-address-covers).
- **What the user sees.** The account appears with its owner's name like a
  shared account, with only its folder `JOURNAL`, which counts only the
  messages the user can open, and without sync times. On the Accounts page
  it is under **Shared with you**, marked *By address*, with the user's
  addresses and their periods. The user searches, opens and downloads these messages like their
  own mail, also with API keys and devices, but never sees an envelope, and
  their `to:` filter does not search envelopes.
- **Who gives it.** Only the account's owner, on the
  [account's page](./accounts.md#the-account-s-page), to a user of their
  customer group (not to an auditor, not to themselves). The addresses the journal
  copies are delivered to and generated journal addresses cannot be given.
  An admin sees a user's entries and can remove them, but gives none on
  accounts that are not theirs; on the command line the operator lists them
  with `./archivum account access NAME` and removes one with
  `./archivum account access-remove ID`.
- **Handing over.** When an employee leaves, give their predecessor's
  address to the successor from the next day: the predecessor's entry ends
  on their last day, the successor's starts the day after. Nothing carries
  over by itself.
- **Shared addresses.** Several users may hold the same address, such as
  `info@example.com`, also in overlapping periods: each sees all of its mail
  in their period, and the entries are marked shared. The same user cannot
  hold one address twice in overlapping periods.
- **Distribution lists.** An address covers mail whose envelope names it.
  If the journal copies do not list a list's members, give the list's
  address to its members.
- **Ending it.** Removing an entry, or narrowing its period, takes effect on
  the user's next request; mail they downloaded stays with them. Removing
  the user or deleting the account completely deletes the entries. A
  removed account keeps them, as it keeps its shares: they can be removed
  and their periods narrowed, not widened, and no new ones are added.
  Moving the user or the account into another customer group ends the
  entries that would cross groups. An account that gets a new owner in the
  same group keeps its entries; the new owner sees, changes and removes
  them.
- **Log.** Every read through an address is in the
  [audit log](./audit-log.md#shared-accounts) like a read of a shared
  account, and the owner sees it in their Log. Giving, changing and removing
  entries are recorded too.

Older envelopes, received before the upgrade that brought access by
address, get the keys it looks up in the background; until then their
messages are not opened by an address. `./archivum status` and the
account's `addressKeysLeft` in the API show an estimate of how many are
left.

The JSON API has `POST /api/accounts/{name}/address-access`,
`PATCH` and `DELETE /api/address-access/{id}` and, for admins,
`GET /api/users/{name}/address-access` (see the
[JSON API](../reference/api.md#access-by-address)).

## Auditor access

For a tax audit or the work of a tax advisor, an owner can give an auditor
read-only access to some of their accounts for a limited time (the
unmittelbarer Datenzugriff of GoBD, see
[Data access in a tax audit](./retention.md#data-access-in-a-tax-audit-z1-z2-z3)).
The auditor searches, opens and downloads that mail and its attachments, and
nothing else. Every access is in the owner's [Log](./audit-log.md#auditors).

### Auditor logins

The operator creates the login: on the users page with **Add user** and the
role **Auditor**, or with `./archivum user add NAME --auditor` (see
[CLI](../reference/cli.md#auditors)). The password is generated and shown once.

- An auditor belongs to one [customer group](#customer-groups) and reads only
  grants of owners in that group. A tax advisor who works for two customers
  of a shared instance gets one login per customer group, for example
  `meier.stb-schmidt` and `lindqvist.stb-schmidt`.
- The role never changes: an auditor is never an admin, owns no accounts,
  receives no shares and has no API keys. The users page shows it as
  `auditor`.
- Moving an auditor to another group (**Change group**) ends all its grants;
  the dialog says so. Removing it ends them too; they stay in the owners'
  lists as history.

### The first sign-in

At the first login the auditor chooses their own password, then sets up
[two-factor authentication](#two-factor-authentication), which auditors
cannot turn off (an admin resets it). With more than one active grant, the
auditor then chooses the case to open. Until these steps are done the app
shows only them and sends nothing else. An auditor without an active grant
cannot log in.

The auditor's app has **All mail**, **Log** and **Profile**. A banner names
the case, its owner, the last day of access and the message period, and
says that every access is recorded. With several grants, **Audit case** in
the banner switches to another one; the app then starts again on that
case's mail. The granted accounts are in the folder column as `name · owner`,
with the granted folders only and without counts. The profile has no API
keys tab.

![The auditor's view of a case](../public/screenshots/auditor-view.png)

### Granting access

Owners open **Auditor access** in the navigation (shown while you own
accounts) and click **Grant access**:

- **Auditor's login name:** the exact name the operator gave the login. A
  name that is not an auditor of your customer group, unknown or not, gets
  one answer: "There is no auditor with this name in your customer group."
- **Case:** a label you and the auditor see, such as *Betriebsprüfung
  2021–2023*.
- **Accounts:** one or more of your own accounts, each with **All folders,
  also later ones** or only the folders you tick. A folder created later is
  covered only with all folders. smtp (journal) accounts cannot be granted.
- **Messages from / to:** optional; only mail of these days, in your
  browser's time zone, the last day included. A **to** day needs a **from**
  day: the dialog refuses a to day alone and says why, because it would give
  access to all older mail.
- **Access from / until:** 28 days from today unless you choose others. The
  access ends after the last day, and at most 365 days after its start or
  after its latest extension.
- Your password and, with 2FA, a code.

Enter in a field of the dialog grants access too, as the button does: it
shows what is missing, or sends the request.

![The Auditor access page](../public/screenshots/auditor-access.png)

The table lists every grant with its accounts, period, validity, state and
the auditor's last access (their newest login, search or read in your Log):

- **Active**, **Not started** or **Expired**;
- **Suspended** while you or the auditor are locked; unlocking restores it;
- **Ended**, with the reason: revoked by you or by the operator, a move of
  you or the auditor to another customer group (the auditor is then no
  longer named), its accounts moved to another owner or deleted, or the
  auditor's login removed. An ended grant stays as history.

**Extend** in a grant's menu moves its last day later, again with your
password and code. What a grant covers cannot be changed: to change it,
revoke it and grant access anew. **Revoke** ends the access at once, also
the auditor's open sessions; it cannot be undone.

- An account that moves to another owner (`./archivum account move`) leaves your
  grants; a grant left without accounts ends.
- A removed account stays in its grants until it is deleted completely: the
  auditor can still read its mail inside the grant's period until the purge.
- Admins revoke any grant with `./archivum auditor revoke ID` (`./archivum auditor list`
  lists them); your list then says "Revoked by the operator".

Granting is also possible with
[`/api/auditor-grants`](../reference/api.md#auditors).

For the Datenüberlassung (Z3) of the same case, ask the operator for a
[GoBD export](./gobd-export.md) of the grant: `./archivum export --format gobd
--grant ID` exports exactly its accounts, folders and message period, also
before the access starts or after it ended, but not once it is revoked. The
export is in your Log as the operator's, with the grant.

## API keys

Scripts, cron jobs and other tools use an API key instead of your login.
This also works for admins and everyone with 2FA or passkeys: the second
factor is checked when the key is created, not on every use.

In your profile, on the **API keys** tab, enter a name (like *backup
script*), choose the scopes and when the key expires, confirm with your
password and, if you use 2FA, a code, then click **Create API key**. The key
is shown once: copy it right away. It cannot be shown again; create a new
one if it is lost.

- **read** lets the key search and read your mail, also in the accounts
  shared with you, download messages and attachments, and see your
  accounts and their status.
- **sync** lets it start syncs of your accounts.
- **annotate** lets it read and change your own [tags and
  notes](#tags-and-notes), on messages you can read.
- **metrics** (admins only) lets a monitoring system read the instance
  metrics, `GET /api/metrics`: IDs and counts, no names and no mail. It
  is a key's only scope; choosing it clears the others. It stops working
  when its owner is no longer an admin. See
  [Metrics](./operations.md#metrics).

A key can do nothing else: no logins, no profile or account changes, no
user management, also for an admin. How to use a key is described in the
[JSON API](../reference/api.md#api-keys).

The table shows each key with its last 4 characters, its scopes, its state
(active, expired or revoked), when it expires and when it was last used.
**Revoke** stops a key at once, after asking. You can have up to 20 active
keys; revoked and expired keys stay listed for 30 days.

![Profile page, tab API keys](../public/screenshots/profile-api-keys.png)

Changing your password keeps your keys, so scripts do not break. Revoke a
key if it may be known to others.

Admins see the number of keys per user on the users page and can list and
revoke any user's keys on the user's page. A password reset by an admin
revokes the user's keys unless the admin unticks the box. Locking a user
suspends their keys until the user is unlocked; removing a user deletes
them. On the command line, `./archivum user api-keys NAME` lists and
`./archivum user revoke-api-keys NAME` revokes a user's keys.

## Devices

Apps such as archivum for Mac sign in through the browser: you confirm
each device once, and it then has its own access, which you can revoke at
any time. Auditor logins cannot sign in devices.

When you sign in in the app, it opens your browser at the archive. Log in
there if you are not logged in yet. The page **Sign in a device** names the
app and the device, the user it signs in to, what the device may do (read
and search your mail and keep an offline copy of your own accounts, start
syncs, keep your own tags and notes), and an 8-digit code. Check that the
app shows the same code: if it does not, or if you did not start a sign-in,
click **Cancel**. Otherwise confirm with your password and, if you use 2FA,
a code, or with a passkey, and click **Sign in device**. The browser goes
back to the app, which is then signed in. A link that is not valid shows no
form and leads nowhere; start the sign-in again in the app.

![Confirming a device sign-in](../public/screenshots/device-sign-in.png)

In your profile, the **Devices** tab lists your devices with the app, the
state (active, expired or revoked), when each was signed in, when it was
last used and when it last checked its offline copy. **Revoke** signs a
device out at once, after asking; the app must then be signed in again, and
it deletes its offline copy the next time it connects. The list shows
**Deletion of offline copy requested** at such a device; it cannot show
whether the app has deleted the copy. You can have up to 20 active devices;
revoked and expired ones stay listed for 30 days, and one with a locked
offline copy or a requested deletion until the copy can no longer be deleted
from here, at most 60 days after the device's last refresh. A device that is
not used for 60 days expires. A device signed in before version 1.16.0 keeps
no offline copy until you sign it in again.

![Profile page, tab Devices](../public/screenshots/profile-devices.png)

Changing your password, removing a passkey or turning off 2FA signs out all
your devices. At their next connection their offline copies are locked until
you sign in there again. If you have lost a device, revoke it first, so that
its copy is deleted. If you changed your password first, use **Delete
offline copy** next to the device; the app deletes the copy the next time it
connects.

Admins see a user's devices on the user's page and can revoke one or all of
them, and request the deletion of a locked offline copy; resetting the
user's password or 2FA, or removing their passkeys, signs them out too and
has their offline copies deleted, and locking a user suspends their devices
until the user is unlocked. The [Log](./audit-log.md) has each device
sign-in and revocation in the group **Devices**; what a device reads or
syncs is in the groups of those actions, marked with the device's name. Mail
fetched for an offline copy is in the group **Devices**; what you read in
the copy is not recorded.

## Tags and notes

Apps such as archivum for Mac can keep your own tags and a note on each
message. The archive stores them, so all your devices show the same. The web UI
does not show them.

**The archive shows them only to you**, also on messages of accounts shared
with you: not to admins, the account's owner or auditors. The
[Log](./audit-log.md) records that you changed tags or a note and on which
message, never what they say; admins can see that entry, and it stays when you
delete them. Whoever runs the server can technically read them, as all mail. If
the archive uses [content
encryption](../reference/security.md#database-encryption-per-account), they are
encrypted in the database. That protects them in a copy of the database without
the archive key, not from whoever runs the server.

**They never change the mail.** They are not part of exports, the GoBD export
or the [tamper evidence](./tamper-evidence.md).

**They go when your access to the message ends**, for example because retention
deleted it or a share ended. The archive no longer shows them from then on and
deletes them within about an hour while the web server runs; an app with an
offline copy removes them at its next check. If you get access again later,
they do not come back. A legal hold keeps the mail, not your tags and notes.
Backups keep them until the backup is deleted.

**Changes on two devices.** If you change the same note on two devices while
one is offline, the app keeps both texts, one below the other; a text that
already stands there as a paragraph of its own is not repeated. A changed note
wins over a deleted one. If one device adds a tag and the other removes the
same tag, the change that reaches the archive last counts.

**Limits:** a note of up to 16 KiB, up to 32 tags of 64 characters on a
message, tags and notes on up to 50,000 messages or 32 MiB per user, and
changes to up to 50,000 messages a day. What does not fit, also when two notes
are put together, is not saved in the archive: the app keeps it on that device,
marks it and tells you. Changes over the daily limit are not marked; the app
sends them later.

**Changes that can be lost:** a change made offline to a message you can no
longer see (the app tells you); changes a device has not sent yet, if its
offline copy is deleted, for example because you revoke the device; and
changes made after a backup, if the archive is restored from it.

A device signed in without the permission for tags and notes gets it when you
sign it in again.
