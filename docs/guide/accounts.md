# Accounts and providers

An account is one IMAP mailbox. Its password is stored in PostgreSQL,
encrypted with AES-256-GCM using `ARCHIVUM_SECRET_KEY`. A mailbox at
Microsoft or Google can sign in with its provider instead; see
[Sign in with Microsoft or Google](#sign-in-with-microsoft-or-google).

Every account belongs to one user, who alone sees it and its mail. Accounts
added in the web UI belong to you; names are unique per user. Everything on
this page is done in the web UI; where a command is shown, the operator runs
it on request (there `--user` picks the owner; see
[CLI](../reference/cli.md#accounts)).

Two other kinds of account have no server and are never synced:

- An **import account** holds mail from files (mbox, Maildir, `.eml`); see
  [Importing mail](./importing.md). Only renaming, moving and removing apply.
- An **smtp account** receives a copy of every message from your own mail
  server, so nothing deleted between two syncs is missed, whereas an IMAP
  account is a *snapshot* of the mailbox at each sync; see [Journaling with
  Postfix](./journaling.md). It can be enabled, disabled, renamed, moved and
  removed. Admins add it (Add account → **SMTP journaling**, or
  `./archivum account add-smtp`) and alone change its addresses, because an
  address decides who receives the copies. The operator opens the archive's
  SMTP port for your mail server first. The owner brings in the mail from
  before journaling with **Import existing mail from IMAP**; see
  [Journaling](./journaling.md#bring-in-the-mail-from-before-journaling).

## Adding an account

**Web UI:** **Accounts** in the navigation → **Add account**. The form is a
page of its own; **Accounts** at its top, **Cancel** and the browser's Back
lead back. When the operator has set up the sign-in with Microsoft or
Google, the page starts with **Sign in with Microsoft** and **Sign in with
Google**; see [Sign in with Microsoft or Google](#sign-in-with-microsoft-or-google).
Every other mailbox uses the form below them:

| Field | Notes |
|---|---|
| Name | Shown in the archive and used in commands (`./archivum sync --account NAME`). Suggested from the login's domain (`me@example.com` → `example`) or the server until you type your own. Can be changed later. |
| IMAP server | Host name, see [Providers](#providers). A server in your own network must be allowed by the operator first, see [Login checks](../reference/security.md#login-checks). |
| Connection security | `TLS` (port 993) for almost every provider. `STARTTLS` uses port 143. `None` is for local tests only. |
| Port | Leave empty for the default of the chosen security. |
| Username, password | Usually the full email address. Gmail and iCloud need an app password. |

The server logs in before it saves anything; if the login fails, the form
says why (the server cannot be reached, the TLS connection failed, the
login was refused, no answer in time, …) and nothing is stored. The IMAP
server's own message is in the server log. Too many checks in a short time
are refused for a while; see [Login checks](../reference/security.md#login-checks).
After saving, the first sync starts right away.

**Command line** (operator):

```sh
./archivum account add personal --host imap.example.com --username me@example.com
```

Options: `--port`, `--tls tls|starttls|none`, `--include FOLDER`,
`--exclude FOLDER` (both repeatable), `--password-stdin`, `--skip-check`.
See the [command reference](../reference/cli.md#accounts).

## Providers

| Provider | IMAP server | Notes |
|---|---|---|
| Microsoft 365, Outlook.com | `outlook.office365.com` | **Sign in with Microsoft**; Microsoft accepts no password. |
| Gmail, Google Workspace | `imap.gmail.com` | **Sign in with Google**, or an [app password](https://myaccount.google.com/apppasswords) (needs 2-step verification; a Workspace admin can turn app passwords off). |
| mail.de | `imap.mail.de` | Regular password. |
| GMX | `imap.gmx.net` | Enable IMAP in the web settings first. |
| WEB.DE | `imap.web.de` | Enable IMAP in the web settings first. |
| iCloud | `imap.mail.me.com` | Needs an [app-specific password](https://support.apple.com/en-us/102654). The username is the full address. |
| Your own server | your host | Any standard IMAP server works. |

All of these use TLS on port 993, the default. The sign-in with Microsoft or
Google needs the operator to have registered the archive with that provider;
without it, the buttons are not there, and Microsoft mailboxes cannot be
added.

### Gmail

Gmail shows labels as IMAP folders, so one message appears in many folders.
Deduplication stores it once, but each copy is still downloaded. Archive only
the folders that contain everything, in the web UI under *Folders* or, by the
operator:

```sh
./archivum account add gmail --host imap.gmail.com --username me@example.com \
  --include "[Gmail]/All Mail" --include "[Gmail]/Sent Mail"
```

Folder names are localized (`[Gmail]/Alle Nachrichten`);
`./archivum account folders gmail` shows the exact names.

## Sign in with Microsoft or Google

A mailbox at Microsoft (Outlook.com, Microsoft 365) or Google (Gmail,
Workspace) signs in at the provider instead of with a password, once the
operator has registered the archive with that provider
([operator steps](./operations.md#sign-in-with-microsoft-and-google)). The
archive then stores the provider's grant (a refresh token, encrypted like a
password), never your password. The sign-in only works from the archive
opened at its public address (`ARCHIVUM_PUBLIC_URL`), because the
provider sends the browser back there; elsewhere the page says so.

**Adding.** On the **Add account** page, click **Sign in with Microsoft** or
**Sign in with Google**. The provider's sign-in opens in the same tab: sign
in with the mailbox and allow the access it asks for. The provider sends you
back to the archive, which logs in to the provider's IMAP server with the
grant and shows the form for the new account: the name (the address,
suggested) and the username (the address the sign-in named; change it only
if the mailbox logs in under another one). If the server marks folders as
trash or spam, the form asks about them as for any account
([Choosing folders](#choosing-folders)). **Save** adds the account, and its
first sync starts. Its server (`outlook.office365.com` or `imap.gmail.com`,
TLS on port 993) comes from the provider and cannot be changed later, nor
can the username; there is no password. Save within 10 minutes, in the same
browser session; a user can have 5 sign-ins in progress at a time. If the
sign-in is cancelled at the provider, nothing changes.

![The Add account page with Sign in with Microsoft and Sign in with Google above the form for other mailboxes](../public/screenshots/account-add.png)

**Google: access to mail.** Google's consent page lets you untick the access
to mail. The archive needs it and asks you to sign in again and allow it.

<a id="reconnect"></a>

**Sign-in needed and Reconnect.** When the provider no longer accepts the
grant (the password was changed, the access was removed, an admin of the
tenant blocked it, or a Google app in testing let it expire), the account
gets the tag **Sign-in needed** on the Accounts page and on its page, and
its syncs fail at once without reaching the mail server, so the usual
[alerts](./syncing.md#alerts) follow. Its owner clicks **Reconnect** on the
account's page (or in its row menu) and signs in again with the same
mailbox; back in the archive, the account's page says it is connected again,
the tag goes and a sync starts. A sign-in with another mailbox is refused
and changes nothing: an account never changes its mailbox, so users it is
shared with never see another mailbox's mail.

![Morgan's Accounts page: outlook with the tag Sign-in needed, and gmail](../public/screenshots/accounts-sign-in.png)

**Switching a Gmail account.** A Gmail account with an app password can
switch to the sign-in with Google: **Switch to Google sign-in** in the menu
of its page or its row, then sign in with the account's address. The
account keeps its archived mail and its folders, signs in with Google from
then on and cannot switch back to a password. The app password is deleted
from the archive; revoke it in your Google account too.

Only the owner of an account reconnects or switches it. Users it is shared
with see **Sign-in needed** too, but no action. Removing an account ends
its grant: at Google the archive revokes it, unless another account in the
archive still signs in to the same Google account; the grant then stays for
that account and ends when the last of them is removed and that revocation
succeeds. At Microsoft, remove the archive's access in your account's
settings once no account in the archive signs in to that mailbox any more.
A revocation at Google also ends the sign-in of that Google account in
other instances that use the same Google Cloud project (see
[Google Cloud](./operations.md#google-cloud)).
The same steps are in the
[API](../reference/api.md#sign-in-with-microsoft-or-google).

## The Accounts page

**Accounts** in the navigation lists your accounts as a table: name, type
(*snapshot (IMAP)*, *complete (SMTP)* or *imported*), state (*Sign-in
needed*, *failing*, *disabled*, *receiving*, or a spinner while a sync runs;
*Encrypted*, *Encrypting* or *Decrypting* for [encryption](#encryption)),
number of messages and the last sync, import or received message. A row's
actions are in its menu (**⋮**):

| Account | Row menu |
|---|---|
| IMAP | **Reconnect** (when the sign-in is needed), **Sync**, **Check server**, **Edit**, **Disable** or **Enable**, **Switch to Google sign-in** (a Gmail account with an app password), **Remove** |
| smtp | **Mail server setup**, **Import existing mail from IMAP**, **Edit**, **Disable** or **Enable**, **Remove** |
| Import | **Remove** |

While an account syncs, **Sync**, **Check server** and **Remove** wait; so
does **Import existing mail from IMAP** while an import from IMAP runs.
**Mail server setup** is there for every smtp account, also when the server
has no `ARCHIVUM_SECRET_KEY` and nothing else can be changed. On a phone
the table keeps name, state and actions; messages and last activity show
under the name.

![The Accounts page: the accounts as a table, with each account's actions in its row menu](../public/screenshots/accounts.png)

Accounts other users [shared](./users.md#shared-accounts) with you follow in
the table **Shared with you**: name, owner, access, type, messages and the
owner's last sync, and *Sign-in needed* when the owner has to sign in again.
They have no menu, because only the owner manages them; the name opens the
account's mail. A journal account whose owner gave you
[access by address](./users.md#access-by-address) is there too: its access
is *By address*, with your addresses and their periods and, for an address
others hold too, a note that they see the same mail; a shared account's is
*Whole account*. The note under the table says what reading by address
opens.

![Pat's Accounts page: the own account team, and under Shared with you personal, shared by demo, and journal, read by address with jordan@example.com](../public/screenshots/accounts-shared.png)

<a id="the-account-s-page"></a>

### The account's page

The account's name in the table (or **Edit** in its menu) opens its page;
Back, reload and bookmarks work, and **Accounts** at the top leads back. At
the top: the name with its tags, **Sync** and **Check server** (IMAP
accounts; **Reconnect** first when the sign-in is needed) and a menu with
**Disable** or **Enable**, **Switch to Google sign-in** (a Gmail account with
an app password) and **Remove**. Tiles
show the messages, the messages *Only in archive* (a link, when there are
any), the folders archived and the last sync with its last error (smtp: the
last message received; import: the last import).

Then come the sections. IMAP: **Connection** (name, server, security, port,
user name; for an account that signs in with a provider, name, provider and
user name), **Schedule** and **Folders**. smtp: **Connection** (name and
addresses), **SMTP secrets** (admins), **Mail server setup**, **Exchange
Online journal addresses** (admins), **Access by address** and *Imports
from IMAP*. Import: its folders. Each section has its own **Edit**, which opens its form in place,
with **Save** and **Cancel**; saving one section sends only its own fields
and keeps what you typed in the others. Without `ARCHIVUM_SECRET_KEY`
the page only shows the account.

**SMTP secrets** is where the mail server's login comes from
(`ARCHIVUM_SMTP_AUTH=required`, the default; see
[Log in with an SMTP secret](./journaling.md#log-in-with-an-smtp-secret)). The
account's owner, who is an admin, sees the user name (`smtp-` and the
account's ID) and the secrets: the last four characters (`mas_…x7qm`), the
state (*active*, *expiring*, *expired*, *revoked*), when each was created,
until when it is valid and when it was last used. **New secret** asks for
your password, and with 2FA on a code, and for how long the current secret
stays valid (7 days by default; *No, revoke it at once*, or up to 30 days).
The dialog then shows the user name, the secret and the line for Postfix's
password map, each with a copy button. The secret is shown only there and
only once: closing the dialog removes it, and neither the page nor a reload
shows it again. **Revoke** ends a secret at once, after asking; the mail
server's next message is refused and stays in its queue. With
`ARCHIVUM_SMTP_AUTH=off` the section says that mail servers need no
secret.

**Exchange Online journal addresses** (admins) are what Microsoft 365
delivers the account's journal reports to, without a login (see
[Exchange Online](./journaling.md#exchange-online)). The section lists them
like the secrets, by their last four characters (`journal-…q7rz`), and says
when Exchange Online cannot deliver yet. **New journal address** asks for
your password (and a code), and for how long the current address stays
valid; the dialog then shows the address and the line of the journal rule,
once, each with a copy button. Below the list are the Exchange Online
PowerShell lines for the tenant's admin, with the archive's SMTP host name.
Journal addresses and secrets are separate: each section lists, creates and
revokes only its own kind, and a grace period applies to the current one of
the same kind.

**Mail server setup** shows the Postfix lines filled in with the account's
address. With logins (`required`) they add the archive's own transport and
the password map line with the account's user name; put the secret in place
of `mas_…` and the name and port of the archive's SMTP server in place of
`[archive.customer.example]:587`. With `off` they send to
`[127.0.0.1]:2525`, the guide's local default.

![The page of the smtp account journal: Connection, SMTP secrets with one active secret, and the Mail server setup with the login lines](../public/screenshots/account-smtp.png)

**Access by address** lists who reads the journal mail of which address
(see [Access by address](./users.md#access-by-address)): the user, the
address and the period, and *Shared address* when another user holds the
address in an overlapping period. **Edit** opens the entry's period under
the table, with the user and the address above it, and **Save** and
**Cancel**; **Remove** ends the entry at once. To give access, type the
user's exact name and the address and press **Add**: *Received from* starts
at today, *Received until* is optional and its day is included (days in
UTC). Each is a field of its own with a calendar. A first day is needed,
and the last day must not be before it: the form says so and sends
nothing until it is corrected. Before you add it, the form warns when someone else holds the
address in an overlapping period, because both then see all of its mail.
While older envelopes still get their address keys, the section says how
many are left. A removed account's section lists its entries to shorten
or remove them, and gives no new access.

![The section Access by address of the smtp account journal: pat and jo with their addresses and periods, and the form to add one](../public/screenshots/account-address-access.png)

**Encryption** says whether the account's mail is encrypted in the
database, and what is going on while it is being switched; see
[Encryption](#encryption) below.

The last section, **Shared with** (not for smtp accounts), lists the users
who may read the account's mail, each with the day it was shared and
**Remove**. To share, type the user's exact name and press **Share**; an
unknown name says so. A removed account keeps its list, so shares can still
be ended, but it cannot be shared again. See
[Shared accounts](./users.md#shared-accounts) for what a shared user can do.

![The page of the account personal: the tiles, then Connection, Schedule, Folders open for editing, and Shared with, with pat](../public/screenshots/account-detail.png)

### Encryption

With **encryption** on, the subjects, addresses and text of an account's
mail, its attachment texts and envelopes are stored encrypted in the
database (content encryption; the message files are protected by
encryption at rest, which the operator must have turned on). Whoever copies
the database without the archive key cannot read them. Search in the
account then finds words and word beginnings of 3 letters or more, not
parts of words (see [Encrypted accounts](./web-ui.md#encrypted-accounts)).
What stays readable is in
[Security](../reference/security.md#what-stays-readable): among it the
copies in other accounts of a deduplicating customer group, the search
terms in the audit log, and old backups and database logs from before the
switch.

The account's page has a section **Encryption** with the state in a
sentence:

- **Switch on…** turns it on, after a dialog that says what changes. New
  mail is encrypted at once, and the archived mail in the background: a
  progress bar shows the messages done. The owner switches on an account
  that has a message store of its own; an account that shares its customer
  group's message store gets one first (a copy of the messages it shares
  with other accounts of the group, counted against the group's quota), so
  an admin or the operator switches it on (the section tells its owner
  so). An admin switches on another user's account on that user's page
  (**Users**, the user, **Accounts**, **Switch on…**; see
  [Managing users](./users.md#managing-users)), or with the API,
  `PUT /api/accounts/NAME/encryption?owner=USER` with `{"on": true}` (see
  [Content encryption](../reference/api.md#content-encryption)); the
  operator uses `./archivum account encrypt NAME on`.

  ![Switching on encryption for another user's account](../public/screenshots/user-account-encryption-on.png)

  A customer group whose
  [encryption default](./users.md#encryption-default-and-lock) is on
  creates its new accounts encrypted.
- **Switch off…** is only for the account's owner: admins and users the
  account is shared with cannot. It opens a danger dialog that asks for
  your password (and a code, with 2FA) and for the account's name typed
  in; **Switch off** stays disabled until the password (and the code) is
  filled in and the name matches; Enter in a field of the dialog switches
  off too, once the button is enabled. The archived
  mail is then decrypted in the background and is readable in the database
  again, also in every copy made from then on. When the owner's customer
  group locks it, **Switch off…** is disabled, with a note. The operator
  switches off with `./archivum account encrypt NAME off --yes`, also refused in a
  locked group.

![The page of the encrypted account private: the Encryption section with its state and Switch off…](../public/screenshots/account-encryption.png)

![Switch off encryption for private: the password, the authentication code and the account's name typed in](../public/screenshots/account-encryption-off.png)

While the background work waits, the section says why, with the number of
messages it waits for:

| Note | Meaning |
|---|---|
| Waiting until the account has its own message storage | The copy of the shared messages (the separation) still runs. |
| Waiting for the storage split of an upgrade to finish | Messages from before message stores that other accounts still share wait for the [storage split](./users.md#deduplication). |
| N messages have a missing or damaged file | Run `./archivum verify`, which names the files, and restore them from a backup; the work goes on once they are back. |
| N messages are busy with other background work | A deletion run or a job of these messages runs; the work goes on by itself. |

`./archivum status` shows the same. The page of a removed account only shows the
state. Every switch is recorded in the
[audit log](./audit-log.md) (`account.encryption`, and
`account.encryption_done` when the background work ends).

## Choosing folders

By default every folder is archived, spam and trash included. When you add
an account in the web UI and the server marks folders as trash or spam, the
form asks before saving: **Save without them** or **Save with all folders**.
It asks before the first sync, because archived mail stays in the archive
even if you deselect its folder later.

To change the selection:

- **Web UI:** on the account's page, **Edit** under *Folders*, then **Save
  folder selection**. The list comes live from the server; checked folders
  are archived, and roles the server reports (Trash, Spam, Sent, …) show
  next to the names. The section lists the archived folders with their
  messages, and the ones left out under *Not archived*.
- **Command line** (operator): `./archivum account folders NAME` shows which folders
  will be archived, with their roles, and suggests a command to skip spam and
  trash. `./archivum account set-folders NAME --exclude Spam --exclude Trash`
  replaces the selection.

## Changing an account

**Edit** under *Connection* on the account's page opens the form for name,
server, port, security, user name and password; **Save** stores them. Leave
the password empty to keep it. A new server, port, security or user name needs
the password again: the saved one is never sent to another server or for
another user. Any change to the connection is checked with a real login
first. An account that signs in with Microsoft or Google has only its name
to change here; its sign-in changes with **Reconnect**. The operator can set
a password on the command line with `./archivum account set-password NAME`.

### Schedule

**Edit** under *Schedule* sets how often the web server syncs the account:
the server's default, every 15 minutes to every day, or **Not on the
schedule**; **Save schedule** stores it. The operator, on the command line:

```sh
./archivum account set-schedule work --sync-interval 30m
./archivum account set-schedule work --sync-interval manual
./archivum account set-schedule work --sync-interval default
```

See [The schedule](./syncing.md#per-account) for the server's minimum and what
**Not on the schedule** does.

### Renaming

Change the name under *Connection*; the page stays open under the new name,
with whatever is open in its other sections. Or, by the operator:

```sh
./archivum account rename postmaster@example.com example
```

The archived mail moves with the account. The stored password is encrypted
again for the new name, so renaming is refused while the account syncs; try
again afterwards. Names of removed accounts stay taken, and removed accounts
cannot be renamed.

## Disabling and removing

**Disable** keeps everything and only stops the automatic sync; a sync
started by hand (button or `./archivum sync --account NAME`) still runs. To keep
only the web server's schedule away from an account, use **Not on the
schedule**; see the [comparison](./syncing.md#per-account).

**Disable** and **Remove** are in the row menu and on the account's page;
both ask first.

**Remove** keeps the archived mail: it stays searchable and still shows the
account and folder it came from, with the account marked *removed* in the
folder column. Removed accounts are folded under *Removed accounts* at the
end of the Accounts page, in a table of their own; each has a page with its
tiles. The stored password is deleted and the account is never synced again.
This cannot be undone, and the name stays taken: a new account needs a
different name, or the removed account is deleted completely (below). An
account without archived mail is deleted completely right away.

The operator's commands for both:

```sh
./archivum account disable NAME
./archivum account remove NAME
```

### Deleting a removed account completely

A removed account keeps its mail for ever unless an admin deletes it
completely. This is for accounts that should never have held mail, for
example an import into the wrong account, whose mail is (also) somewhere
else. The operator, on the command line:

```sh
./archivum account purge NAME --dry-run      # what would happen
./archivum account purge NAME                # asks for the number of messages to delete
./archivum account purge NAME --count 42     # the same, for scripts
```

In the web UI, **Delete completely…** is in the row menu of an admin's own
accounts under *Removed accounts* (a click on the heading unfolds them) and
in the menu of the account's page. It opens the preview in a dialog; the
dialog names only your own accounts that keep copies and counts the rest as
kept in accounts you do not own;
**Delete completely** is enabled only once the number of messages to delete
is typed, exactly. When something is in the way, the dialog names the rules
and holds and offers no button: remove the rules and release the holds on
the **Retention** page first. The web server then deletes in the background.
The row and the account's page show *Being deleted completely* with the
messages deleted so far, also for a purge confirmed elsewhere (another
browser tab, the command line), and the account disappears when it is done.
Other users' removed accounts are deleted by the operator with
`./archivum account purge NAME --user USER`.

![Deleting the removed account old-provider completely: the preview and the field for the number of messages](../public/screenshots/account-purge.png)

A purge is only possible when:

- the account is **removed** (`account remove` first);
- **no retention rule** covers it or one of its folders. Remove the rules
  first, on the **Retention** page or by the operator with
  `./archivum retention rule remove ID`, deliberately: a protected account is never
  deleted by accident;
- **no legal hold** names it, also a released one (its record keeps the
  account), and no active hold covers any of its mail;
- it is not being synced, filled or imported into, and no other purge is
  open.

The command names every rule and hold in the way. Otherwise it shows how
many locations are removed, how many messages are deleted because this
account has their last location, and how many are kept because they are also
in other accounts (on the command line with owner and account), then asks for
the number of messages to delete.

- A message **also in another account**, of any user, stays there unchanged,
  file included.
- A message whose **last location** is in this account is deleted like a
  [retention deletion](./retention.md): a deletion record (hash, size, dates; no
  subject, sender or recipients), a deletion entry for the next signed
  [attestation](./tamper-evidence.md), and its file stays for
  `ARCHIVUM_RETENTION_FILE_GRACE` so that restoring the last dump still
  works.
- Then the folders and the account are deleted, with its fills, imports,
  smtp addresses and sync history. The name is free again.

The [audit log](./audit-log.md) records the confirmation (*Account deletion
confirmed*), each batch and the end (*Finished deleting account*), with the
account, owner, locations removed and messages deleted and kept.

The purge runs in batches of 500 messages. An interrupted purge (Ctrl-C, a
crash) leaves a consistent removed account and resumes with the same
command, without asking again, or when the web server starts (so a purge
confirmed in the web UI needs nobody to resume it). Meanwhile
`account list` shows *removed (being deleted)*, the web UI *Being deleted
completely*.

A purge is **cancelled** when a retention rule or a legal hold for the account
appears while it runs, or when it would delete more messages than confirmed.
The row returns to its normal state (**Delete completely…** in its menu) and,
if the page was open meanwhile, says that the deletion was cancelled. The audit
log has the reason (*Cancelled account deletion*, with a note such as
"retention rule #12 added"), and a new preview names the rule or hold now in
the way. The operator cancels an open purge by hand with
`./archivum account purge NAME --cancel` (the web UI has no cancel button), for
example when the account was moved to another user after the confirmation.
What a cancelled purge already deleted stays deleted, with its records; the
account stays removed with the rest of its mail, consistent and searchable.
To go on, remove the reason and run `account purge` again (or **Delete
completely…**): it shows a new preview and asks for the new number.
