# Security

## What is protected how

| Asset | Protection |
|---|---|
| IMAP passwords | Encrypted in PostgreSQL with AES-256-GCM, bound to the account's internal ID (so a stored password cannot be moved to another account), using `ARCHIVUM_SECRET_KEY`. API responses never contain them. A saved password is only used for the server, port, connection security and user name it was saved with; changing one of them needs the password again. |
| OAuth refresh tokens | An account that signs in with Microsoft or Google stores no password, only the refresh token the provider issued: encrypted in PostgreSQL with AES-256-GCM using `ARCHIVUM_SECRET_KEY`, under a context of its own bound to the account's internal ID (so it cannot pass for an IMAP password or move to another account). Access tokens are kept only in memory and are not used after they expire. API responses, logs and error messages never contain either. Removing the account clears the stored token. If no other account in this archive signs in to the same Google account (accounts of every user and customer group count, disabled ones and ones waiting for a new sign-in too; removed accounts do not), the archive then asks Google to revoke it (one attempt; a failure is logged, the removal stands, and the user can remove the app's access in their Google account). If another account in this archive does sign in to the same Google account, the token is not revoked and the grant stays at Google, so that account keeps syncing; the removal's audit entry records `oauth_grant_in_use`. The grant then ends when the last of these accounts is removed and that revocation succeeds, or when the user removes the app's access in their Google account. Until then the removed account's refresh token stays valid at Google too: a backup taken before the removal still holds it, sealed, and whoever has that backup and the secret key could use it. Removals of accounts of the same Google account run one after the other, so of two at the same time the later one revokes. An account added, or switched to the sign-in with Google, while a removal revokes may lose its new grant and then needs a reconnect. At Google a revocation ends every grant the same Google account gave to the app's Google Cloud project, so it also ends the grant of that Google account in another instance using the same project, which the archive cannot see (see [Google Cloud](../guide/operations.md#google-cloud)). At Microsoft the user removes the app from their account once no account in this archive signs in to it any more. A lost secret key means every OAuth account must be reconnected. A sign-in in progress keeps its PKCE verifier, and for a new account the refresh token until the account is saved, in a row of its own, usable for at most 10 minutes, encrypted the same way under a context bound to the sign-in and to the browser session that started it. Of the `state`, the row holds only its SHA-256. Using the sign-in deletes the row; an expired row is no longer used and is deleted by the server's hourly cleanup, or earlier at the next start of a sign-in. A grant the archive does not keep (another mailbox, no access to mail, a failed login check, a sign-in that expires unsaved), and the grant a reconnect replaces, are not revoked at the provider: at Google a revocation ends every grant the same Google account gave to the app's Google Cloud project, also one that an account in this archive, or in another instance using the same project, keeps. The user can remove the app's access in their Microsoft or Google account. |
| Archived mail (message files) | With [encryption at rest](#the-archive-key) on, every message file is stored encrypted with AES-256-GCM (`<sha256>.enc`) and written encrypted from the first byte, so no plaintext of it reaches the disk; the key is kept apart from the data. A key file on the same disk as the data protects copies and backups of the data directory, not snapshots of that disk. Without encryption at rest, plain `.eml` files, **not encrypted**: use an encrypted disk. |
| Archived mail (database) | For an account with [content encryption](#database-encryption-per-account) on, its subjects, addresses, body text, the text extracted from attachments for search, attachment names, Message-IDs, the other header fields of conversations and envelopes are stored sealed with AES-256-GCM, under a content key that only the archive key or a recovery key opens; search runs on keyed tokens. Everything else in PostgreSQL **is not encrypted**, also with encryption at rest: the content of accounts without content encryption, folder names, account and user names, sizes and dates, the audit log with its search terms, and legal holds with their filters (see [What stays readable](#what-stays-readable)). Use an encrypted disk; a hosted instance must keep PostgreSQL on an encrypted volume whose key is kept away from its snapshots. |
| Exports and backups | `export` and `backup` write files with mode 0600 in directories with mode 0700. Exports are unencrypted, also with encryption at rest (an export is meant for a mail client: delete it once used); an export inside the data directory gets a warning while encryption at rest is on. Without encryption at rest the database dump is unencrypted; with it, `backup` encrypts the dump while `pg_dump` writes it (`*.dump.enc`, the plaintext only passes through a pipe), next to a copy of the keyring wrapped under the archive keys, and refuses without the archive key. A dump opens only with a key of its time. On an archive with any sign of encryption at rest, `restore-dump` writes only authenticated data into `pg_restore` unless the operator passes `--plaintext`. On an archive that never used encryption, dumps are not authenticated: whoever can write the backup location can run SQL as the database superuser on the next restore, so protect it like the database. `restore-dump` runs `pg_restore` in one transaction, so a damaged dump changes nothing. `BACKUP-NOTE.txt` names the secret key and the fingerprints of the archive keys but never contains a key, and `pg_dump` and `pg_restore` get the database password in their environment, not on the command line. That environment holds nothing else of the app: without Docker Compose, `backup` and `restore-dump` give them only the libpq variables of the app's connection (`PGHOST`, `PGPORT`, `PGUSER`, `PGDATABASE` and `PGPASSWORD` as the app resolves them, which counts `PGHOST`, `PGPORT`, `PGUSER`, `PGDATABASE`, `PGPASSWORD` and `PGPASSFILE` of the process where the URL leaves them out; and, from `ARCHIVUM_DATABASE_URL` only, `PGSSLMODE`, `PGSSLROOTCERT`, `PGSSLCERT`, `PGSSLKEY`, `PGSSLSNI`, `PGSSLNEGOTIATION`, `PGTARGETSESSIONATTRS`, `PGCHANNELBINDING` and `PGREQUIREAUTH`, each with the value the app takes where the URL leaves it out, the certificate files under `$HOME/.postgresql` included, and an empty `PGREQUIREAUTH` left out; and always `PGGSSENCMODE=disable`) and, when set, `PATH`, `HOME`, `TMPDIR`, `TZ`, `LANG`, `LC_ALL`, `LC_CTYPE`, `LC_MESSAGES`, `LD_LIBRARY_PATH`, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `OPENSSL_CONF`, `KRB5CCNAME` and `KRB5_CONFIG`, never an `ARCHIVUM_*` variable, nor one under an old name (`KEEPIA_ARCHIVE_*`, `MAIL_ARCHIVE_*`), nor another variable of the process. `pg_dump` and `pg_restore` get the TLS and authentication settings of the app's connection, with GSSAPI encryption off (`PGGSSENCMODE=disable`, which the app never uses), or the commands refuse to run; libpq and OpenSSL apply these settings in the tools, Go's TLS in the app. A TLS or authentication `PG*` variable of the process that the URL does not override, a service (`PGSERVICE`, `PGSERVICEFILE`, `service`), a client key password (`PGSSLPASSWORD`, `sslpassword`), a verify-ca or verify-full connection without a root certificate, settings that do not give the app's connection attempts, or a tool too old for a setting make both commands refuse before `backup` writes its audit entry or the dump, before `restore-dump` decrypts the dump, and before either runs `pg_dump` or `pg_restore` ([Backups without Docker](../guide/operations.md#backups-without-docker)); `./archivum` runs them in the database container with `docker compose exec`, which passes on no variable of the host. A copy of the data directory holds the message files as they are stored, and the keyring only wrapped under the archive keys. A [GoBD export](./cli.md#export-format-gobd) is plaintext too, outside any encryption at rest: with Docker Compose it goes to `/export` (`EXPORT_DIR`, outside the data directory), and an output inside the data directory gets a warning while encryption at rest is on. Its `STATEMENT.txt` is signed with the [attestation key set](#the-attestation-key) (Ed25519, and ML-DSA-65 too once the key set is hybrid), never with the archive key or `ARCHIVUM_SECRET_KEY`, under its own header and, for ML-DSA-65, its own context, so it never passes for an attestation nor an attestation for it. |
| Your mail servers | Only read: `EXAMINE`, `BODY.PEEK[]` and, to [reconcile](../guide/syncing.md#reconcile), `UID FETCH 1:* (UID FLAGS)`. Never `STORE`, `EXPUNGE` or a read-write `SELECT`. |
| The web UI | Login with user name and password, sessions in PostgreSQL, limits on failed logins, and the browser protections below. |
| The web and worker containers | With Docker Compose both run as a non-root user, without capabilities and with a read-only file system: they write only to the data directory (`/data`) and a small `/tmp` in memory. An override file that runs them as root or writes elsewhere needs its own settings. |
| User passwords | Only stored as Argon2id hashes (64 MiB, 3 passes). |
| TOTP secrets | Encrypted with AES-256-GCM using `ARCHIVUM_SECRET_KEY`, bound to the user ID. Recovery codes are stored only as keyed HMAC-SHA-256 hashes. |
| Passkeys | Only the public keys are stored; the private keys never leave the user's devices. |
| Tags and notes | The archive shows a user's own tags and notes on messages only to that user, and only while they can read the message. While the archive has a content key ([content encryption](#database-encryption-per-account) was switched on for an account or as a group's default), all of them are stored sealed, with the same limits as sealed mail: whoever runs the server can technically read them. Without a content key they are **not encrypted** in the database. |
| API keys | Only their SHA-256 and last 4 characters are stored; the key is shown once. A `read`, `sync` or `annotate` key reaches only the endpoints of these scopes for its owner: the owner's mail and own tags and notes, the accounts shared with them and the journal mail their [access by address](#access-by-address) opens. A `metrics` key, which only an admin can create and which has no other scope, reaches only `GET /api/metrics` (IDs and counts, no names). See [Login](#login). |
| Device tokens | Only their SHA-256 is stored: the access token (15 minutes) and the refresh token (60 days without use) of a native app signed in as a device, and the sign-in code (60 seconds, once). Like an API key, a device reaches only the endpoints of its scopes for its owner: the owner's mail and own tags and notes, the accounts shared with them and the journal mail their access by address opens; unlike an API key, it can also keep an [offline copy](#offline-copies) of its owner's own accounts. See [Device sign-in](#device-sign-in). |
| The setup token | Only its SHA-256 is stored, with the time of the first start with it. It creates the first admin once, only while no user exists and for 7 days, and is compared in constant time. It is never logged, never in the audit log, and never reaches the server in a URL. See [Login](#login). |
| The audit log | Every search, read, export, login and change on the server is recorded. Reads in an [offline copy](#offline-copies) on a device are not: the log holds only which mail the device fetched. The trigger refuses changes and deletions for every role. See [Audit log](../guide/audit-log.md) for what it covers and what it cannot stop. |
| Retention and deletion | Nothing is deleted without a [retention rule](./cli.md#retention) and a reviewed, confirmed [deletion run](./cli.md#deletion); rules, legal holds and runs are admin-only and recorded in the audit log. Database triggers refuse to delete a location whose period has not ended or that is on hold (for a hold with a search filter: what search found; the program keeps the rest of its scope), and a message row without its deletion record. A message stays while any location of it, in any user's account, has no rule or an unexpired one, or is on legal hold. |
| Removal of archived mail | Daily signed [attestations](./cli.md#attest) record which messages were archived; see [The attestation key](#the-attestation-key). Tamper-evident, not tamper-proof. |
| SMTP secrets and journal addresses | Only their SHA-256 and last 4 characters are stored; each is shown once, like an API key. A secret lets a mail server hand over mail for its one smtp account, nothing else: it reads nothing. A journal address (`journal-` and 256 random bits as the local part of an address) is the same kind of credential for a sender that delivers without a login: Exchange Online, or an Exchange Server on premises whose address the operator lists in `ARCHIVUM_SMTP_MICROSOFT_NETWORKS`. It lets that sender hand over journal reports for its one smtp account, nothing else. See [The SMTP server](#the-smtp-server). |
| Alert mail | Only to admins who confirmed their address with a mailed code (SHA-256 of the code stored, 30 minutes, 5 tries, 3 codes per hour); only over TLS to the one relay the operator configured, its password read from a file and never logged. A mail names accounts, owners and customer groups, never error texts, folders, server names or mail data. See [Alert mail](#alert-mail). |
| The SMTP port | Off by default. With `ARCHIVUM_SMTP_AUTH=required` (the default once it is on) a mail server must log in over TLS with a secret of the smtp account it delivers for, or, only when `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` is set and only from Exchange Online's sending ranges or the addresses the operator lists there for an Exchange Server on premises, deliver journal reports over TLS to a journal address of that account; the port may then face the internet. With `off`, only clients in `ARCHIVUM_SMTP_ALLOWED_NETWORKS` may connect, and the port must never face the internet. See [The SMTP server](#the-smtp-server). |

## Login

Every API request needs a login, an API key or a device token, except the
login itself, the setup of the first admin (`POST /api/setup`, below), the
two endpoints of the device apps (`POST /api/device/token` and
`/api/device/revoke`, which take the app's code or token in the body; see
[Device sign-in](#device-sign-in)), `/healthz`, `/healthz/jobs`, the API
description `/api/openapi.json` and the API version `/api/version` (no
build version). The page code (`/`, `/oauth/callback`, the device sign-in
page `/device/authorize`, `/assets/`, the web app manifest and its icons)
is public; it contains no data. Which route needs what is set in one table
(`internal/web/routes.go`); a route not listed there, or a new one without
an access level, needs a login.

- **Users** are created by admins in the web UI or with `./archivum user add NAME`
  (`--admin` for admins). There is no self-registration; the first admin of
  a hosted instance is created once with the operator's setup link.
  Passwords generated
  by the server (new users, resets) have about 99 bits of entropy, are shown
  once and must be replaced by the user at the first login; until then the
  server refuses every other request. Passwords need at least 12 characters; there are no
  other rules, so a long passphrase is fine.
- **The setup link** creates the first admin of a new instance from
  configuration ([Start from configuration](../guide/getting-started.md#start-from-configuration)).
  The operator sets a setup token (`ARCHIVUM_SETUP_TOKEN_FILE`: 32 to 256
  printable characters, `./archivum setup token` makes one of 256 random bits, not
  one of the instance's keys) and sends the link `<public URL>/#setup=<token>`.
  The token sits in the fragment, which browsers never send: it reaches no
  server log, proxy log or `Referer`. The page removes it from the address
  bar at once and sends it in the body of `POST /api/setup`, the only route
  that takes it. That route creates exactly one admin, and only while no user
  exists, setup was never completed, and the token matches and is under 7
  days old, counted from the first start with it; in one transaction it
  creates the admin, records the setup as complete for good and consumes the
  token. The database keeps only the token's SHA-256, compared in constant
  time. A start with another token starts a new window, a start without one
  revokes it, and the first user created any other way (`./archivum user add`)
  completes the setup too, so a token set later never works. A wrong or
  expired token counts as a failed login of the address (below). The answer
  is a login, and the new admin must set up TOTP before anything else. The
  token is never logged and never written to the audit log; the web server
  logs that the link is waiting, never the link. **Remaining risk:** whoever
  opens the link before the customer becomes the admin. The operator sees the
  setup in `./archivum status` (`setup: complete since …`) and in the audit log
  (`user.setup`, with the client address), and sends the link only over a
  channel the customer alone reads.
- **Sessions** end after 7 days without use and after 30 days at the latest.
  Logging out, a new password (`./archivum user set-password`), locking
  (`./archivum user lock`) and removing a user end their sessions at once. A
  new password, a lock, a removed passkey and a change of 2FA also end what
  had begun but not finished: logins with a password, passkey registrations,
  and API keys, device sign-ins and auditor grants being confirmed. The
  browser only gets a random token in an `HttpOnly`, `SameSite=Strict` cookie;
  the database stores its SHA-256, so a database copy contains no usable
  sessions.
- **Two-factor authentication:** TOTP uses 6-digit RFC 6238 codes with a 30-second period and one-step clock tolerance. Administrators must have TOTP enabled and cannot disable it. A user with mandatory TOTP enabled but without setup is restricted to completing setup. TOTP challenges expire after 5 minutes, are single-use, accept at most 3 codes, and include a version check so resets win over in-flight logins. Recovery codes are shown once, are one-use, and are stored only as keyed hashes. The PDF and text downloads are made in the browser from the codes on screen; the server does not send the codes again.
- **Passkeys** (WebAuthn) replace password and TOTP at the login. They are
  bound to the host of `ARCHIVUM_PUBLIC_URL`, so a look-alike site cannot
  use them. Every passkey login needs user verification (Face ID, Touch ID,
  Windows Hello or the security key's PIN). Any authenticator is accepted
  (attestation `none`). A sign count that does not go up rejects the login,
  as it points to a copied authenticator. Adding a passkey needs the
  password, and a TOTP or recovery code if the user has 2FA on. Removing a
  passkey ends the user's other sessions. Admins with mandatory TOTP must
  still set it up: a passkey session is restricted like a password session
  until then. Starting a passkey login needs no session. It is limited to 30
  per minute per address (IPv6: per `/64`), and to 50 started in 5 minutes
  per address (IPv6: per `/64`) and 200 per IPv6 `/48`. The total of 50,000
  started in 5 minutes only bounds memory and the table. Like the other
  limits, these counters are kept in memory, and a restart resets them.
  Passwords stay: an account never depends on passkeys alone.
- **API keys** let scripts read mail (`read`), start syncs (`sync`), read and change their owner's own tags and notes (`annotate`) or, for admins, read the instance metrics (`metrics`, alone in its key: only `GET /api/metrics`, with IDs and counts and no names), and nothing else: logins, the profile, users and account changes stay with the session and the command line. Creating a key needs the password and,
  with 2FA on, a code; using it needs nothing else. A key is 256 random bits
  (`ma_` and 52 base32 characters), shown once; the database stores its
  SHA-256 and the last 4 characters, so a database copy contains no usable
  keys. A key never reaches more than its owner may, and only the scope
  `annotate` opens something that a session does not: the owner's own tags and
  notes. The owner's role, lock and gates (a password to change, 2FA to set up)
  are checked on every request. Locking a user suspends their keys, an admin's password reset
  revokes them (unless the admin keeps them), removing the user deletes
  them. The user's own password change keeps them: scripts should not break
  on a routine change; the profile lists them for revocation. Each key may
  make 600 requests per minute; more than 30 invalid keys per client address
  (IPv6: per `/64`) and minute answer `429`, without touching the password login limits. A key
  request that waits more than 60 seconds for the key checks ahead of it
  from its address also gets `429`. Keys never appear in logs or in the
  audit log.
- **Devices** (native apps such as archivum for Mac) are signed in through
  the browser with the password and, with 2FA on, a code, or with a
  passkey; the app then uses tokens of its own and never sees the password.
  With the scope `read`, a device can also keep an [offline
  copy](#offline-copies) of its user's own accounts, which an API key
  cannot. Otherwise it does no more than an API key with the same scopes.
  Its invalid tokens and codes count in the same per-address limit. See
  [Device sign-in](#device-sign-in).
- **Failed logins:** after 5 failures for a user name within 15 minutes, the
  name is blocked for 1 minute, then 2, 4, 8 and at most 15 minutes for every
  further failure. 20 failures from one address (IPv6: per `/64`) within 15
  minutes block that address for 15 minutes. Behind a reverse proxy, set
  `ARCHIVUM_TRUSTED_PROXIES` to it: otherwise every client counts as the
  proxy's address, and 20 failures from anyone block every login through
  the proxy for 15 minutes, and wrong setup tokens block the setup link for
  everyone. Failed passkey logins and wrong setup tokens count for
  the address only (IPv6: per `/64`). An IPv6 client usually gets a whole
  `/64`, so changing addresses within it does not escape the limits. Logs and
  the audit log keep the full address. The server log, like the audit log,
  keeps the name of a failed login only if it is a valid user name, so a
  password typed into the name field is not logged.
  Wrong names and wrong passwords get the same answer
  and take the same time. An attempt holds its place in these limits from
  the moment it starts, so parallel attempts are decided as if they came one
  after another and cannot get past the limits. An attempt waits at most 60
  seconds for the attempts ahead of it; after that it gets `429` with
  `Retry-After: 60`. User names that are not
  valid share one counter. The counters live in memory and reset when the
  server restarts.
- Behind a reverse proxy, the server sees the proxy's address for every
  client, so all clients share the address limit; the limit per user name
  still applies. Close to the address limit, logins through the proxy are
  checked one after another.

Each user sees only their own accounts, the accounts other users shared with
them and the mail found in them, and the journal mail their [access by
address](#access-by-address) opens. A message is shown to each user with only
the locations of accounts they may see, also where several accounts share one
stored copy of it ([Message storage](#message-storage)). Other accounts and
messages answer `404`, also when someone guesses a message ID. Admins see only
their own mail, what was shared with them and what their access by address
opens.

A conversation, and the list of the messages of one conversation (`thread=`),
show only messages the reader may see. They are found by the links between
messages, and linked messages the reader may not see are left out before the
answer. Leaving them out takes work too. For readers of shared accounts, for
access by address and for auditors, the audit log also notes how many of the
messages shown they see only that way, and that check goes through all copies
of these messages. So how long such answers take can depend on mail in other
accounts.

Every user belongs to exactly one customer group, and every account to its
owner's group. An account's owner shares it only with a user of the same
group, one user at a time, and only for reading. A share request answers the
same `404` for a name that does not exist and for a user of another group,
and the store and the database refuse a share across groups. Moving a user or an
account to another group ends every share that would cross groups. Access by
address follows the same rules: an owner gives it only to a user of the same
group, a request answers the same `404` for a name that does not exist and for a
user of another group, the store and the database refuse it across groups, and
moving a user or an account to another group ends every such access that would
cross groups. An
auditor login belongs to one customer group. An owner grants it read access
only to their own accounts and only if it is in the same group; a grant
request answers the same `404` for a name that does not exist, for a user who
is not an auditor and for a user of another group, and the store and the
database refuse a grant across groups. An account that moves to another owner
leaves the grant. Moving the auditor or the owner to another group revokes
the grant and ends the auditor's sessions on it at once. Users who are not
admins never see names of users of other groups, except in older
Log entries from the time that user was still in the same group. Admins see
every group's users, accounts, audit log, retention rules and holds, but no mail
except their own, what was shared with them and what their access by address
opens: a hold's number of matched
messages is shown only for a hold on the admin themselves or on one of their
own accounts, and the preview of deleting an account completely names only
the admin's own accounts that keep copies of its mail. An admin adds a legal
hold with a search filter in the web UI only over their own mail; a filter over
other users', a customer group's or the whole archive's mail is the operator's,
with `./archivum hold add`. Deletion runs depend on the scope of
every hold, never on its filter: a run's figures show an admin nothing about
what a filter finds in other users' mail. Filter holds over other users' mail that an admin added in the
web UI before version 1.6.0 stay in force; the operator lists them with
`./archivum hold list` and decides whether to keep them. Groups separate customers
inside one instance: they share one database, one archive directory, one
secret key and one backup, and, apart from messages stored before the
upgrade until the storage split has copied them (below), no stored message.

### Message storage

Mail is stored per account, or per customer group where the group
deduplicates: the accounts of such a group share one copy (one database row
and one file) of a message they all archived. A group's setting is chosen
when it is set up and is fixed for good once the first account enters the
group. No message row or file is shared between groups, except messages
stored before the upgrade to message stores until the storage split has
copied them (below).

Groups that already had accounts when message stores were introduced
deduplicate within the group, as before, until the operator chooses for
them (`./archivum status` names them; `./archivum group set-deduplicate`). Choosing "no
deduplication" gives every account of the group its own copy of what it
shares with the others, by a background job. Messages stored before the
upgrade and held by accounts of several groups are copied by the storage
split, a background job the upgrade starts, so that each group has its own
copy; until it has run, they stay one shared copy (`./archivum status` shows its
progress; `./archivum verify` counts what is not split yet as long as the split or
a separation is queued or running, and names each such message once none is.
A separation that skipped a missing or damaged file waits until the file is
restored, so `verify` counts its messages until then and names the file
itself as missing or damaged). Each copy keeps the archive number and
attestation of the original ([GoBD export](../guide/gobd-export.md)). A copy
may stay in the directory of the store it was first written to while one
store uses it.

Not split, by design: history written before the upgrade that cannot change
(the audit log, attestations, tombstones, deletion records and deletion marks
that name several groups), and records of the operator that cover the whole
instance (the messages matched by instance-wide filter holds, deletion runs).

Sync, import and fill statistics count per account: a message is *new* when
the account did not hold it before. Since 1.6.0, three more things do not
depend on what accounts of other customer groups hold or held:

- whether a message deleted by retention or an account purge is archived
  again: it is skipped only in the accounts and groups it was deleted from,
  and only while that group holds no copy of it;
- when the text of its attachments becomes searchable: in each group, only
  after an extraction that started once that copy was stored (for a copy
  that moves into the group while its extraction runs: when it ends), or,
  when a user or account that could search it moves into the group, as soon
  as the move commits. From then on, other users of the group who save the
  message can search it at once;
- the work of storing a message new to the account's message store: it is
  parsed, synced to disk and indexed as for a message new to the archive. To
  find existing copies of a message by its content, a save reads message rows
  only of the saving account's store (its own rows, rows from before the
  upgrade that the store still uses, and, while the account's storage is being
  separated, rows of its own group's store) and locations only in folders of
  its own customer group, never in other groups' folders. Only storing its row
  and linking its file differ: a new file gets a directory entry and its
  changed directory is synced, where an existing file is synced itself; a new
  row is inserted, where an existing one is looked up. The difference is of the
  order of one database insert and one directory sync and has not been
  measured.

Accepted:

- Within one group, a user who holds the exact bytes of a message can tell
  from these that another account of the group archived it before.
- Messages deleted by a version before 1.6.0 count as deleted in every group
  that holds no copy.
- A purge by a version before 1.6.0 recorded a message only when no other
  account held it. Whether such a message is archived again in the purged
  account's group therefore still depends on whether another account held
  it then.
- After an attachment extraction failed (after three failed attempts in a
  row, or `extractor unavailable`), it is not tried again for later groups
  until an admin runs `jobs retry attachment_text`. Until then, those groups
  cannot search that message's attachment text. A message whose file can no
  longer be read while its stored attachment text can be searched counts as
  such a failed extraction.
- All groups share one job queue, so a group's attachment text can become
  searchable sooner or later when another group's job for the same message
  is already queued or running.
- While a process of a version before 1.6.0 still runs after the upgrade, it
  behaves as before 1.6.0: its search shows attachment text, and its syncs,
  fills and deliveries skip and store messages as before 1.6.0. Stop web and
  worker before upgrading.
- When an account's group changes (the account or its owner moves to
  another group, or a user adopts it) while a sync, fill or SMTP delivery of
  that account runs, at most one message whose group lookup ran just before
  the change can still be parsed or skipped for the old group. The save then
  finds the changed group and stores nothing of that batch: a sync or fill
  does the batch again for the new group, and SMTP answers `451`, so the
  sending server's retry does it again. Nothing the old group's holdings
  decided is stored for the new group; only the time the discarded work took
  falls into a run that the new owner could watch.

Not covered: a message stays in an account after its retention period while
another account keeps it (see Retention and deletion above). A location's
retention end, and the date of a message without a Date header, count from
when the archive first stored the message.

One GoBD export never spans customer groups: a selection whose users and
accounts are not all in one group is refused, never filtered, and the signed
statement names the group and its owners; places of a message in another
group's accounts are never part of it.

A shared user may search, read and download. Managing, syncing, retention
and removal stay with the owner; the shared user gets `404` (`403` for the admin-only purge
routes) for the account's management routes. smtp (journal) accounts cannot be
shared (their owner gives [access by address](#access-by-address) instead) and a
legal hold's filter never searches envelopes, so envelopes (BCC recipients) stay
with their owner.
An unshare takes effect on the user's next
request. Every read of shared mail is in the reader's audit log entries, and
the owner sees reads of their shared accounts as described in
[Audit log, Shared accounts](../guide/audit-log.md#shared-accounts), without the
reader's address, browser or API key name. Two kinds of read do not reach the
owner: a page of a list or search over all of the reader's mail, or a further
page of a named one, whose messages the reader also has through own accounts, and a conversation whose only member
in the shared account is the message that was opened. A legal hold on a shared
account is never shown to the shared user, admins included.

**Auditors** (tax advisors and tax auditors) are logins an admin creates
(on the Users page with the role **Auditor**, `./archivum user add NAME --auditor`,
or `POST /api/users` with `"auditor": true`). The role never changes:
an auditor is never an admin, owns no accounts, receives no shares and holds
no API keys (a key of an auditor opens nothing). An auditor reads only
through an auditor grant: one owner's accounts, all or some of their folders,
an optional message period and a validity window that ends at most 365 days
after its start or after its latest extension.

- **Login:** the generated password must be changed at the first login, and
  TOTP is mandatory and cannot be switched off (an admin resets it); passkeys
  work in addition. Without an active grant the login is refused, only after
  a correct password and second factor. A session is bound to one grant (with
  several, the auditor picks one first) and ends with the grant at the latest.
- **Read-only, deny by default:** an auditor's session may call only the
  routes marked `x-auditor` in the [API description](./api.md): the login, the
  own password, language, 2FA setup and passkeys, the own Log and grants, and
  reading the grant's mail. Every other route answers `403` and is recorded
  as `auditor.denied`. Messages outside the grant's accounts, folders and
  period answer `404`, conversation members included; the account list shows
  only the granted folders, without counts or sync times. Holds and envelopes
  stay hidden.
- **Granting** needs the owner's password and, with 2FA, a code. Only the
  owner grants, and only their own accounts; smtp (journal) accounts cannot
  be granted. The scope cannot be changed later; extending the end needs the
  step-up again.
- **Revocation:** the owner revokes their own grants, any admin and
  `./archivum auditor revoke ID` any grant; it ends the auditor's sessions on the
  grant at once and is final. A grant is also revoked when its last account
  moves to another owner or is purged, when the auditor or the owner moves to
  another group, and before its auditor is removed. A removed (not yet
  purged) account stays in its grants until it is purged: the auditor can
  still read its mail inside the grant's period. Locking the auditor or the
  owner suspends the grant; unlocking restores it.
- **Every request of an auditor that reads archive data is recorded**: the
  account list, every folder listing and search page (also empty ones), and
  every opened message, HTML body, `.eml` download and attachment. Such a
  read fails closed (`503`, nothing sent) when its entry cannot be written.
  Every refused request (`auditor.denied`, with the reason: a route outside
  the allowlist, the password change or 2FA setup still pending, no grant
  chosen yet, or a filter only admins may use) and every grant choice is
  recorded too; a refusal is recorded best effort, and the request stays
  refused whether or not its entry is written. Reads of the auditor's own data are not recorded: the session, the
  status, the own Log and the own grant list. The grant's owner sees the auditor's entries in their Log, with
  the search terms, without the auditor's address, browser or key name, and
  sees revocations by others with "operator" instead of the actor's name. See
  [Audit log](../guide/audit-log.md).

### Access by address

The owner of an smtp (journal) account can let users of their customer group
read the journal mail of given addresses: per user an address, also a shared
one such as `info@example.com`, and a period from a first day on, optionally
up to a last day. Days are counted in UTC; the last day is included.

- **What it opens.** A message of that account whose envelope names the
  address as its sender (MAIL FROM, or the Sender of an Exchange journal
  report) or as a recipient (Bcc, the members of expanded groups and
  forwarding addresses included), and that the archive received inside the
  period. The time received is the archive's own (for a report imported with
  `import --exchange-reports`, the report's date), never the message's Date
  header, which its sender writes; a copy delivered again with the same
  content counts from its first delivery. Addresses are compared whole and
  without regard to case: `anna+news@example.com` is another address. A
  message the account holds without an envelope (copied by a fill or
  imported from files) is not opened by an address. The addresses the
  journal copies are delivered to, and journal addresses, cannot be given.
- **What the user gets.** Search, read and download of these messages, through
  the same routes, API keys and devices as their own mail. They see only the
  journal location of a message, never its envelope, and their `to:` filter
  does not search envelopes. Every route that manages the account answers
  `404`. The owner, admins and auditors see what they saw before.
- **Who gives it.** The account's owner, on the account's page or with
  `POST /api/accounts/{name}/address-access`. Admins see a user's access by
  address and can remove it, but give none on accounts that are not theirs.
  It is never given to an auditor or to the owner. Whoever holds a shared
  address sees all of its mail in their period; the owner's list marks such
  addresses.
- **Ending it.** Removing or narrowing it takes effect on the user's next
  request: sessions, API keys and devices keep no copy of the access. Mail
  the user has already downloaded stays with them. Mail they see only
  through an address is never part of an offline copy. Removing the user or
  deleting the account completely deletes it; a removed account keeps it, as
  it keeps its shares, and its periods can then only be narrowed.
- **Audit.** Every read through it is recorded like a read of a shared
  account, and the owner sees it in their Log (see
  [Audit log, Shared accounts](../guide/audit-log.md#shared-accounts)).
  Adding, changing and removing it are recorded as `account.access_add`,
  `account.access_change` and `account.access_remove`, with the user, the
  address and the period.
- **Encrypted accounts.** For an account with content encryption, the
  envelope's sender and recipients are matched by keyed tags (see
  [Database encryption per account](#database-encryption-per-account)); the
  list of who holds which address is stored readable, like shares.

After the upgrade to the version that brings it, older envelopes get their
address keys in the background (`./archivum status` shows how many are
left); until then their messages are not opened by an address.

## Device sign-in

Native clients (archivum for Mac, later Windows) sign in through the browser, never with the password typed into the app and never with an API key made by hand. The flow is the authorization code grant with PKCE for native apps (RFC 8252, RFC 7636):

- **The confirm page needs a step-up.** The client opens the archive's confirm page in the system browser. It shows the device's name, the app, the logged-in user, the scopes and an 8-digit code that the app shows too, so the user can check that the page belongs to the sign-in they started. Confirming needs the password and, with 2FA on, a TOTP or recovery code, or a passkey with user verification, as creating an API key does; a logged-in browser alone is not enough. The confirm is a JSON `POST` with the `Origin` check of every session request. Auditor logins cannot sign in a device.
- **The code goes only to this computer.** The archive sends the browser back only to `http://127.0.0.1:<port>/callback` or `http://[::1]:<port>/callback`, where the app listens; any other address, `localhost` included, is refused before the password is asked, and the page then redirects nowhere. The code is valid for 60 seconds and once; a second use revokes the device it created. Only the app that started the sign-in holds the PKCE verifier (S256 only), without which the code is worthless.
- **Tokens.** The app gets an access token valid for 15 minutes and a refresh token valid for 60 days, both 256 random bits; the database keeps only their SHA-256, so a database copy holds no usable token. Each refresh replaces both. If the answer to a refresh gets lost, the app can send the replaced refresh token again, as long as neither token of the new pair has been used. It then gets another new pair, and the unused one is dropped. In every other case a replaced or dropped refresh token that is used again revokes the device at once: either the app or a thief has a copy, and the archive cannot tell which. So someone who stole a replaced token can use it until the app has used its new one. If the app stops just before that, for example because the Mac goes to sleep, the thief has access until the app connects again, if it does so within 60 days, and otherwise until somebody revokes the device. The tokens never appear in logs, in the audit log or in a URL. The app keeps them in the Mac's keychain, bound to that device and not synced.
- **The token endpoint takes no browser requests.** `POST /api/device/token` and `/api/device/revoke` read no cookie and refuse every request with an `Origin` header, which browsers always send: a web page cannot use them, and the code or refresh token in the body is the only credential.
- **Apart from the offline copy, a device does no more than an API key.** Its scopes are `read`, `sync` and `annotate`; with `annotate` it reads and changes its user's own tags and notes, with `read` it can keep an [offline copy](#offline-copies) of its user's own accounts; logins, the profile, users, account changes and every other session-only route answer `403`, also for an admin. The owner's role, lock and gates are checked on every request: a lock suspends the device until the user is unlocked and cancels sign-ins confirmed but not yet completed; a password to change or 2FA to set up answers `403`. An admin's password reset, the user's own password change, removing a passkey, an admin's 2FA reset and turning off one's own 2FA sign out all of the user's devices, together with sign-ins confirmed but not yet completed; removing the user deletes them. The SHA-256 of their refresh tokens is kept without a name until the tokens expire, at most 60 days, so that the app learns that it has to delete its offline copy. Each device may make 600 requests and 10 refreshes per minute; more than 30 invalid tokens or codes per client address (IPv6: per `/64`) and minute answer `429`.
- **Users see and revoke their devices** in the profile; admins see and revoke a user's devices on the user's page. For a signed-out device with a locked offline copy, both can request that the copy is deleted. Sign-ins, confirmed sign-ins, revocations, repeated refreshes, reused tokens or codes and requests to delete a copy are recorded in the audit log, and the requests of a device are recorded like requests with an API key, naming the device. For an [offline copy](#offline-copies), the log holds the start of each account's copy and the mail fetched, in batches. It does not hold the device's regular checks for changes, the further pages of an account's list of messages, or what is read in the copy.
- **Remaining risk:** a program running on the same computer as the browser can listen on the loopback port before the app does and take the code; the PKCE verifier stops it only if it did not start the sign-in itself. The matching code is the user's check against a sign-in they did not start. On a computer shared by several users, sign in only on your own account of that computer.

## Offline copies

A device with the scope `read` can keep a copy of its user's mail, to read and search it without a connection.

- **Only own accounts.** Accounts shared with the user and mail they see through access by address are never copied; they stay online. If a message is also in an own account of the user, it is copied through that account.
- **Reads in the copy are not recorded.** The audit log shows which messages a device fetched, in batches with their SHA-256, and when it began to copy an account. It cannot show which of them were opened on the device. This also holds for a message that another user shares and the reader has in an own account: the owner does not see it being read in the copy.
- **Removal.** Mail that retention or a purge deletes, and accounts the user no longer owns, are removed from the copy at the device's next check. A device that is offline keeps them until then.
- **Time limit.** After 30 days without a successful check, the app locks its copy: the mail in it cannot be read until the device has checked again. The operator sets the period with `ARCHIVUM_DEVICE_OFFLINE_DAYS`, from 1 to 60 days.
- **When a device is signed out.** The app deletes its copy at its next connection when the user or an admin revoked the device, when an admin reset the password, the passkeys or 2FA, and when the user was removed. When users change their own password, remove a passkey or turn off their 2FA, and when a token was used twice, the app only locks the copy, also at its next connection. It opens again after a new sign-in of the same user; without one, the app deletes it after 60 days. Until then the encrypted copy stays on the device. The lock is the app's: someone who can use the unlocked Mac login may get around it, because the key is in that login's keychain. So if a device is lost, revoke it before you change your password. If you changed the password first, request the deletion of the copy on the Devices tab of your profile. The app has to connect for that, at the latest 60 days after its last refresh.
- **The archive cannot enforce it.** Locking and deleting the copy is up to the app on the device. A device that never connects again, or a changed app, keeps what it has. Treat a lost device like a lost export.
- **Tags and notes.** A device with the scope `annotate` keeps the user's own tags and notes with its copy, only for messages in the copy, and sends changes made offline at its next connection. The time limit and the removal above apply to them too.
- **Encrypted accounts.** The copy is outside the database encryption and the encryption at rest of the server. The setting **No offline copies** of a customer group rules out copies of its accounts with content encryption. It does not stop the app from reading these accounts online.
- **Legal holds** are not part of the copy. Admins see them online.
- **No archive copy.** The copy is not a backup and not evidence under GoBD. Only the archive on the server is.

## Operator, admin and customer groups

A hosted instance runs in full-service mode: the operator holds the host
(environment, command line, keys, backups) and is the instance's admin in
the web UI; the first admin from the setup link is the operator. The
customers' people are members of their customer group and are never
admins: an admin sees every group's users, accounts and audit log. An
individual instance is one group, with the operator as its only admin.

- **What admins see.** Every group's storage usage, quota and quota state,
  every account's size and name, and the instance's disk and database, in
  the web UI and with `./archivum usage`, but no mail except their own, what was
  shared with them and what their access by address opens (above). Members see the size of their own accounts
  and, when new mail is not archived, that storage is full, never whose
  usage caused it.
- **Metrics.** `GET /api/metrics` is for admins only: a session, or an API
  key with the scope `metrics` alone. It holds IDs, counts, times and fixed
  values: storage of the instance, of each group and per account by ID,
  the disk, the database by table, jobs, users per role and lock state,
  encryption at rest, the last backup, the version, pending migrations and
  SMTP deferrals for storage. It never holds names, hosts, IMAP user names,
  addresses, folders, subjects or error texts, and no exclusive bytes per
  account, which are computed across groups. A label value that does not
  match its fixed pattern is not written. The answer is cached for 15
  seconds. See [Metrics](../guide/operations.md#metrics).
- **Webhook alerts** carry IDs only by default
  (`ARCHIVUM_NOTIFY_WEBHOOK_DETAIL=ids`; see
  [Health endpoints and alerts](#health-endpoints-and-alerts)): webhook
  receivers are often third parties.
- **Alert mail** goes to admins only, with account, owner and group
  names (see [Alert mail](#alert-mail)). Members get none, and their
  requests to the notification settings are refused before anything is
  looked up.
- **The shell.** Whoever holds the host, the database or the archive key can
  technically read all mail; no app path is meant for it, and the
  [archive key](#the-archive-key) does not protect against the operator.
  Exports and imports at the command line are audited, but someone with the
  shell can bypass that. Command-line entries in the audit log carry the
  operating system user and `ARCHIVUM_OPERATOR`, which the app does not
  verify.
- **Support.** The operator has no support access to customers' mail in the
  app. A [GoBD export](../guide/gobd-export.md) is run by the operator at the
  command line on the customer's request, under a legal hold or an auditor
  grant where there is one; it is recorded in the group's audit log as a
  command-line entry. Anything else that involves mail content goes through
  the customer's own users, for example by screen sharing.
- **Logs** of a hosted instance contain customer data: SMTP senders and
  recipients, account, user and folder names, and the texts of server
  errors. The operator treats logs as customer data and covers who reads
  them and how long they are kept in the data processing agreement.

## Network access

Docker Compose publishes the web UI on `127.0.0.1`, so only this computer can
reach it. To use it from your home network or a VPN:

1. **Use HTTPS.** Without it, passwords and session cookies cross the network
   in plain text, and the browser's protection against HTML mail is weaker
   (see [Plain LAN access](#plain-lan-access)). Put a reverse proxy or
   `tailscale serve` in front. The
   server learns that the browser used HTTPS from the proxy's
   `X-Forwarded-Proto: https`, then sets the session cookie as
   `__Host-mail_archive_session` with `Secure` and sends
   `Strict-Transport-Security: max-age=31536000` (HSTS: the browser uses
   only HTTPS for this host name for a year). The header counts only from a
   loopback address or from an address in `ARCHIVUM_TRUSTED_PROXIES`;
   from anybody else it is ignored, so a client cannot choose how the cookie
   is set. Under Docker Compose a proxy or `tailscale serve` on the same
   computer does not connect from loopback: Docker's port publishing hands
   its requests to the container from the gateway of the Compose network.
   Set `ARCHIVUM_TRUSTED_PROXIES` to that address, as in the examples
   below ([Behind a reverse proxy](../guide/audit-log.md#behind-a-reverse-proxy)
   shows how to find it). Until then logging in works, but the cookie lacks
   `Secure` and the `__Host-` prefix and no HSTS is sent; the server logs a
   warning once, naming the address the header came from.

   When a request counts as HTTPS, only the `__Host-` cookie logs in, never
   the plain one: a plain cookie can be planted over plain HTTP or from
   another host name of the domain, and must not log the browser into
   someone else's session. A `__Host-` cookie on a plain request is one from
   a time the header counted; the server does not set that name there, so it
   does not count either, and the next login expires it.

   This protection works only where requests count as HTTPS: with
   `X-Forwarded-Proto: https` from loopback (a proxy or `tailscale serve` on
   the same computer, with the server run without Docker) or from an address
   in `ARCHIVUM_TRUSTED_PROXIES`. In Docker Compose, `tailscale serve`
   included, that needs the variable. Without it every request is plain,
   whatever the proxy is, so a planted plain cookie can still log a browser
   in as the planter.

   Setting, removing or changing `ARCHIVUM_TRUSTED_PROXIES` later, in a
   way that changes whether requests count as HTTPS, makes the cookie each
   browser holds the wrong one, so every user logs in once more. A login and
   a logout end the sessions of both cookies the browser sends.

   Browsers that have seen the HSTS header switch to HTTPS for that host
   name, on all its ports (they do not refuse plain HTTP, they rewrite it to
   HTTPS), and the year counts from the last HTTPS visit, since every answer
   to a request that counts as HTTPS carries the header. So do not serve the
   same name over plain HTTP later (for LAN access, for example): a
   plain-HTTP-only service under that name becomes unreachable in those
   browsers until the year is over.
2. **Allow the host name** you type in the browser in
   `ARCHIVUM_ALLOWED_HOSTS` (comma-separated, without port). Requests with
   other names are rejected with `host not allowed` and logged.
3. **Publish the port** only as far as needed with `WEB_BIND`. With a proxy
   or `tailscale serve` on the same computer, keep the default `127.0.0.1`.

Do not forward the port from the internet to the web UI.

### Tailscale

`tailscale serve` provides HTTPS with a certificate for the machine's name in
your tailnet and forwards to the local port. In `.env`:

```sh
ARCHIVUM_ALLOWED_HOSTS=localhost,127.0.0.1,mac.example-tailnet.ts.net
ARCHIVUM_PUBLIC_URL=https://mac.example-tailnet.ts.net
# The gateway of the Compose network, which tailscale serve connects from.
ARCHIVUM_TRUSTED_PROXIES=172.18.0.1
```

Use your Compose network's gateway address; [Behind a reverse
proxy](../guide/audit-log.md#behind-a-reverse-proxy) shows how to find it. With
it, the session cookie is `Secure` and HSTS is sent.

Then:

```sh
docker compose up -d web
tailscale serve --bg 8080
```

Open `https://mac.example-tailnet.ts.net` from any device in your tailnet.

### Reverse proxy in the home network

For example [Caddy](https://caddyserver.com) on the same computer, with a
name that resolves in your network:

```text
archive.home.example {
    reverse_proxy 127.0.0.1:8080
}
```

With `ARCHIVUM_ALLOWED_HOSTS=localhost,127.0.0.1,archive.home.example`
and, for passkeys, `ARCHIVUM_PUBLIC_URL=https://archive.home.example`.
The proxy must pass the original `Host` header (Caddy does by default);
otherwise the server's same-origin check rejects changes.

Caddy sends `X-Forwarded-Proto` and `X-Forwarded-For`. Under Docker Compose
it connects from the gateway of the Compose network, so set
`ARCHIVUM_TRUSTED_PROXIES` to that address, for example
`ARCHIVUM_TRUSTED_PROXIES=172.18.0.1`. Then the session cookie is
`Secure`, HSTS is sent, and the audit log and the login limits see the
clients instead of the proxy. `ARCHIVUM_TRUSTED_PROXIES` names the
proxies whose `X-Forwarded-Proto` and `X-Forwarded-For` headers are
believed; list only the proxy, and only if all access goes through it. See
[Behind a reverse proxy](../guide/audit-log.md#behind-a-reverse-proxy).

### Plain LAN access

`WEB_BIND=0.0.0.0` and the computer's LAN address or name in
`ARCHIVUM_ALLOWED_HOSTS` work without a proxy, but without HTTPS anyone in
the network who can read the traffic can take over a session. Use this only
in a network you fully trust. Browsers offer passkeys only over HTTPS or on
`localhost`, so they do not work this way.

Browsers also send the Fetch Metadata headers (`Sec-Fetch-*`) only over HTTPS
and to `localhost` (`127.0.0.1`, `::1`). Over plain HTTP on any other address
(a LAN or VPN address) the server's guard against requests from HTML mail
([HTML mail](#html-mail)) therefore does nothing, in every browser. After
**Load remote images**, an image in a mail that points at the archive's own
address then reaches the API with your session, in every browser. In
Chromium, which sends the session cookie because the navigation began in the
mail frame, a link in a mail to an external page that redirects back to the
archive can also open a mail's HTML (also with its remote images loaded), its
`.eml` or an attachment in a new tab. A page of another service under the
same host name (on another port) or the same domain counts as the same site:
its images and links to the archive carry your session too. Nobody can read
the answers and nothing can be changed, but these requests leave audit
entries in your name, some open IMAP connections, and a mail opened with its
remote images tells its sender that it was opened. The other browser
protections still hold over plain HTTP: the `Host` check, the `Origin` check
on changes, the `SameSite=Strict` session cookie, the mail frame's sandbox
and CSP, the server's link rewrite and, in Chromium, the web UI's link
blocker. HTTPS, as above, or `http://localhost` on the computer itself
restores the guard.

So that this does not go unnoticed, the server logs a warning ("the web UI
is used over plain HTTP under a host name other than localhost or a loopback
address") the first time a browser uses it this way under each allowed host
name, with that name as `host`. It does not warn for `localhost`, names under `.localhost`, loopback
addresses, or HTTPS, direct or through a proxy whose `X-Forwarded-Proto`
counts.

## The SMTP server

With `ARCHIVUM_SMTP_LISTEN` set, the web server accepts mail for
[smtp accounts](../guide/journaling.md) from a mail server. How it decides who
may hand over mail depends on `ARCHIVUM_SMTP_AUTH`.

**`required` (the default).** Port 587 may be public, for customers' mail
servers that connect over the internet from changing addresses. The gate is:

- **Mandatory TLS.** The server does not start without a certificate. It
  offers `AUTH` only after `STARTTLS` and answers `AUTH` before it with
  `523`. `MAIL` without TLS gets `451`. The Postfix setup in the
  [journaling guide](../guide/journaling.md#log-in-with-an-smtp-secret) verifies
  the certificate and the host name (`smtp_tls_security_level = secure`), so
  a man in the middle cannot strip `STARTTLS` and read the secret.
- **A secret per smtp account.** `AUTH PLAIN` or `AUTH LOGIN` with the user
  name `smtp-<account ID>` and a secret of that account: `mas_` and 256
  random bits, stored only as SHA-256 plus a 4-character hint, shown once
  ([`account smtp-secret`](./cli.md#smtp-secrets)). A login hands over mail only
  for the addresses of its own account. Every `MAIL` checks the secret again,
  so a revoked or expired secret stops working at the next message, also on
  an open connection. A wrong login answers `535`; a missing one, or one for
  another account's address, answers `451`, so the mail server keeps the copy
  queued instead of dropping it.
- **Journal addresses for Exchange Online.** Exchange Online sends journal
  reports without SMTP AUTH. An smtp account can have journal addresses
  instead: `journal-` and 256 random bits as the local part, stored only as
  SHA-256 plus a 4-character hint, shown once, with the same grace period,
  expiry and revocation as secrets
  ([`account smtp-secret --journal-address`](./cli.md#smtp-secrets)). A revoked
  or expired journal address is never accepted again, but its SHA-256 and
  hint are kept until the account is purged (a secret's are deleted after 30
  days), so that an import can tell the account's own reports (see below);
  it is listed for 30 days, like a secret. This path is off until
  `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` is set (`builtin`: the Worldwide
  ranges from Microsoft's list of Microsoft 365 IP address ranges, built in;
  or a list of ranges, for example another Microsoft cloud's, or the address
  of an operator's own Exchange Server). Then mail
  without a login is taken only when the client is in those ranges (and in
  `ARCHIVUM_SMTP_ALLOWED_NETWORKS`, if that is set), the connection uses
  TLS, and the recipients are usable journal addresses of one smtp account.
  Without a login, an address whose local part does not start with
  `journal-` is answered `451` as before, so other senders still need a
  secret. Every Exchange Online tenant sends from these ranges: the address,
  not the range, says which account the mail is for, so whoever knows a
  journal address can hand over mail for its account, as with a secret.
  Exchange Online verifies the archive's certificate and host name when its
  connector is set up as the
  [journaling guide](../guide/journaling.md#exchange-online) says, and so
  does an Exchange Server on premises when its send connector is set up as
  the [journaling guide](../guide/journaling.md#exchange-server-on-premises)
  says (`-RequireTLS $true -TlsAuthLevel DomainValidation -TlsDomain`), so the
  address does not cross the internet in clear text. An unknown, revoked or
  expired journal address, and a local part that starts with `journal-` but
  is not well formed, get `550`; a client outside the ranges or without TLS
  gets `451`. Failed journal addresses are **not** counted per client
  address: Microsoft's addresses are shared by every tenant, so such a count
  would let any Microsoft 365 user stop every customer's journal reports, and
  a 256-bit address cannot be guessed. For an operator's own Exchange Server
  they are not counted either: that server relays the mail of all its users,
  so such a count would let any of them stop its journal reports by sending
  to made-up journal addresses. Their log lines are rate-limited. A
  journal address is never logged and never stored in an envelope; logs name
  its ID and hint.
- **Exchange Online journal reports.** The archive stores the message
  attached to the report, byte for byte, not the report. Its envelope comes
  from the report's fields (sender, To, Cc, Bcc and recipients, with expanded
  groups and forwarding), which the tenant states, as a Postfix states its
  envelope; at most 10 000 recipients per report are kept, more are left out
  and logged. Several reports of one message usually merge into one
  location. A message to a journal address that is not a journal report the
  archive recognizes is stored as received; its headers then name the
  journal address to whoever can read the account.
  [`import --exchange-reports`](./cli.md#import) stores a report from the
  tenant's alternate journaling mailbox only if it was sent to a journal
  address of the account named, in any state; that mailbox holds the failed
  reports for every journal address of the tenant, so the others are skipped
  and listed by hint, never stored.
- **Failed logins are limited per address**, like the web login: 20 failures
  within 15 minutes block the client address (an IPv6 address counts per
  `/64`) for 15 minutes, with `454` before its credentials are even looked
  at. There is no limit per user name: a 256-bit secret cannot be guessed,
  and such a limit would let anyone who knows a user name stop that
  customer's journaling.
- **Connection caps and a deadline:** at most 16 connections, at most 8 from
  one address (`ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR`, IPv6 per `/64`), and 60
  seconds to log in; then the connection is closed. More connections get
  `421`. Without an allowlist, when all 16 are in use, a new connection
  instead takes the place of one that has not logged in: the oldest from the
  address that has the most of them. Connections from
  `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` are never closed for this. After 100
  recipients refused with `550` on one connection, further ones get `452`
  without a lookup, and the next message gets `421`. This slows down
  guessing which addresses exist: an unknown address gets `550`, one of
  another account `451`.
- **The allowlist is optional:** with `ARCHIVUM_SMTP_ALLOWED_NETWORKS`
  set, a client must be in it **and** log in, or, for Exchange Online journal
  reports, be in it **and** in the ranges of
  `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` (Exchange Online's, or the
  operator's own addresses for an Exchange Server on premises). If the
  allowlist does not cover those ranges, the server logs a warning at start.
- **Logged without secrets.** A login is logged at info level with the
  client address, the user name and the secret's ID; a failed one at warning
  level with the client address and a reason (`malformed`, `unknown`,
  `wrong_user`, `expired`, `revoked`, `account_removed`, `not_smtp`). A user
  name is logged only in its own format (`smtp-` and digits), otherwise as
  `username_valid=false`, because a customer may type the secret, or a
  mailbox password, into that field. The password, its hash, the SASL bytes
  and any part of a secret are never logged. A password that does not have
  the format of a secret is not even hashed. SMTP logins get no audit entries
  (a public port is scanned all the time); creating and revoking secrets
  does.

**`off`.** For a mail server on a network you control:

- **The allowlist is the only gate.** There is no SMTP login. Clients outside
  `ARCHIVUM_SMTP_ALLOWED_NETWORKS` get `554` before they can send
  anything. Allow the mail server's address, not a whole network the
  internet can reach. Compose publishes the port on `127.0.0.1` unless
  `SMTP_BIND` says otherwise; never forward it from the internet.
- **STARTTLS** is offered when a certificate is configured. Postfix on the same
  host or Docker network does not need it.

In both modes:

- **Limits:** at most 16 connections (more get `421`; for a public port see
  above), 100 recipients per message, (for an Exchange Online journal
  report, whose `RCPT` is the journal address, at most 10 000 recipients
  from the report),
  `ARCHIVUM_SMTP_MAX_SIZE` per message (`50M`), lines up to 1 MiB,
  5 minutes to send a command or a whole message, 1 minute for each answer
  to be read. A message is acknowledged only after it is stored.
- **Storage limits never drop mail.** When a recipient's customer group or
  the instance is beyond its [storage quota](../guide/operations.md#storage-and-quotas)
  plus the SMTP overflow share, or the disk is below its reserve, the
  recipient gets `452 4.3.1`, a temporary answer, never a `5xx`: a mail
  server drops a BCC copy that gets a `5xx` without telling anyone. The
  answer is per recipient; with `required` a transaction holds one account,
  so it covers the whole transaction. The check before the message is
  written is repeated at `DATA`; when every account is deferred, nothing is
  written. The answer is the same whichever limit was reached; with `off`,
  a client in the allowed networks can learn from it which addresses'
  groups are full, as it can learn which addresses exist (`550`). The
  check is a lookup in memory, the same for every group. At most once per
  10 seconds per process, the first check after that time reads the figures
  itself (in `serve` the background read usually comes first): that read
  covers every group, so its time grows with the number of groups and of
  their changes not yet folded, instance-wide, and never depends on which
  group is asked or on any one group's state, apart from a state change
  being written: when some group or the instance changes state, the read
  that writes it takes a few milliseconds more.

  With Exchange Online journal reports the mail server is Microsoft's, which
  retries for only 24 hours: a report deferred longer, or refused with a
  `5xx`, goes to the tenant's alternate journaling mailbox as the attachment
  of a bounce. [`import --exchange-reports`](./cli.md#import) stores it from an
  export of that mailbox exactly as a delivery would have (same location,
  envelope from the report), if it was sent to a journal address of that
  account. It is lost only if the alternate journaling mailbox rejects it
  too, which the [journaling guide](../guide/journaling.md#exchange-online)
  tells the tenant to monitor.
- **The MIME parser sees mail nobody filtered.** Display and search read at
  most 1000 parts, 1000 multipart containers, 20 levels of nesting and 256
  MiB of decoded content per message. Headers are limited too, before they
  take up memory: the message's own to 1 MiB and 10,000 fields, that of each
  part to 1 MiB and 1000 fields, those of all parts together to 4 MiB, and a
  single `Content-Type` or `Content-Disposition` to 64 KiB. A message beyond
  that is stored whole, but shown and indexed only up to the limit. In
  the text kept for search, stretches of more than 510 printable ASCII
  characters without a space are split by added spaces, and so is `<!--`,
  because PostgreSQL would take very long to index them; the stored message
  is not changed. A number, address or
  URL that lies across such a split may not be found. The added spaces count
  towards the limits of the text kept for search (256 KiB per body and per
  attachment, 1 MiB for all attachments of a message), so less of such a text
  is indexed, and a term after that point is not found. The same holds for all text after these limits, and for the end of a
  text with so many different words that PostgreSQL cannot index all of it.
  Words in what PostgreSQL takes for HTML code, for example between `<` and
  `>` as in `<see the contract>`, or after `<script>`, are not indexed either,
  wherever they stand in the text. None of this lets mail in the scope of a
  legal hold be deleted: a deletion does not look at the hold's search filter
  (see [Legal holds](../guide/retention.md#legal-holds)). For search, the
  web server (or a separate worker process, if configured) and `./archivum reindex` also
  extract the text of PDF, Office (DOCX, XLSX, PPTX, ODT, ODS, ODP),
  plain-text, CSV, TSV, Markdown and HTML attachments: in the background,
  one document at a time per worker (one by default), never while a message
  is being received. PDFs are read by PDFium compiled to WebAssembly, which
  runs inside the process in wazero without a file system, network,
  environment variables or output; every PDF gets a new instance that is
  discarded afterwards. Scanned PDFs (without a text layer) are then
  recognised by Tesseract (German and English) compiled to WebAssembly, run
  in wazero under the same rules: no file system, network, environment
  variables or output, a new instance per document that is discarded
  afterwards, and 192 MiB of WebAssembly memory reserved in advance and
  returned after each document. PDFium renders the pages first, one at a
  time: at most 50 pages per PDF and 5.5 megapixels per page. Only the web
  server or the worker recognises scans, one document at a time per process,
  never while a message is being received; `./archivum reindex` does not. A
  process reads only one PDF at a time, also with several workers: the PDF
  reader keeps the documents it reads in a table of the whole process, so a
  PDF exploiting a bug in it could otherwise reach another document read at
  the same time, possibly another user's. Office files are read inside the
  process by Go's standard library (ZIP and XML), not by code compiled from
  C, so they share nothing between documents and are read beside a PDF. Only
  the XML parts that hold visible text are opened, chosen by their declared
  type: relationships, embedded objects, linked files, images and macros are
  never opened, formulas never evaluated, and nothing is run or fetched. No
  DTD is ever read and no entity is ever expanded: XML whose document type
  declaration has an internal subset (where entities would be declared), an
  undefined entity, invalid UTF-8 or more than 256 levels of nesting counts
  as damaged; a plain document type declaration that only names an external
  DTD, as older OpenDocument files carry, is accepted and its DTD ignored.
  Every byte is counted as the XML reader receives it, after unpacking and
  decoding, never taken from the file's own size fields: per Office file at
  most 10,000 ZIP entries (checked before the directory is read), 1,000
  parts, 8 MiB per part, 48 MiB in all, 500 times a part's packed size
  beyond its first MiB, and 4,000,000 XML tokens; a file that reaches one
  keeps the text read until then. Limits: PDFs and Office files up to 25 MiB
  and other text attachments up to 4 MiB; 500 pages and 15 seconds per PDF;
  15 seconds per Office file; 20 attachments and 60 seconds per message; 256
  KiB of text per attachment and 1 MiB per message; 96 MiB of WebAssembly
  memory per document, reserved in advance and returned after each document.
  A hostile PDF can therefore use at most one core for 15 seconds and about
  96 MiB of memory plus its own size while its text is read, a hostile
  Office file one core for 15 seconds and about 131 MiB plus its own size. A
  PDF without a text layer is then recognised (OCR): one core for at most 10
  minutes per PDF and 20 minutes per message. A page render (about 96 MiB)
  and the recognition (about 192 MiB) hold their memory at the same time, so
  a scan can use about 288 MiB of WebAssembly memory plus the instances'
  overhead and its own size. One recognition at a time per process. A PDF or
  Office file beyond a limit, a damaged one, or one that needs a password to
  open is not searchable by its content (an Office file that reached an
  unpacking limit keeps the text read until then). A message whose
  extraction failed or ended the process three times is skipped. When a
  customer group can search a message's attachment text is described under
  [Login](#login). Extracted text, like all message content, is never
  logged.
- **Envelopes reveal BCC recipients.** They are visible only to the owner of
  the smtp account, in the message view and to the `to:` filter. Another user
  who has the same message from IMAP, or reads it through access by address,
  sees neither the envelope nor a match for a BCC recipient. Access by address
  uses the envelope only to decide whether a message is shown.
- **Every refusal is logged** at error level with client address, sender,
  recipients and reason; a journal address is logged only as its ID and
  hint, and refused journal addresses are rate-limited.
  `import --exchange-reports` names journal addresses only by hint too, in
  its output, log and audit entry. Message content is never logged. A
  message Postfix already knows to be too large never reaches the archive;
  only the Postfix log shows it.

## Browser protections

Even with a login, every website open in your browser could try to use your
session. The server therefore adds:

### DNS rebinding

A malicious website can point its own domain at `127.0.0.1` and then read
responses from local servers. Such requests carry the attacker's domain in
the `Host` header. The server only answers requests whose `Host` is in
`ARCHIVUM_ALLOWED_HOSTS` (default `localhost`, `127.0.0.1`, `::1`) and
rejects everything else with `403`.

### Cross-site requests

A website can send requests to `localhost` (but not read the answers).
State-changing requests (`POST`, `PATCH`, `DELETE`) must have an `Origin`
header matching the server and a JSON content type. Over HTTPS, an
`http://` origin does not match. Plain HTML forms and simple cross-site
requests can do neither.

Requests with an API key (`Authorization: Bearer ma_…`) or a device token
(`Authorization: Bearer mda_…`) are exempt. The check protects the cookie,
which the browser adds on its own to a request another site starts. A key
or token request carries its credential in the header itself and never
reads the cookie, also when the key or token is invalid. A page on another
site cannot add an `Authorization` header without a CORS preflight, which
the server never answers with permission, and a page that already knows a
key gains nothing from a visitor's browser. The `Host` check still applies.

The two endpoints of the device apps, `POST /api/device/token` and
`/api/device/revoke` (see [Device sign-in](#device-sign-in)), take a form
body (`application/x-www-form-urlencoded`) instead of JSON and refuse every
request with an `Origin` header, which browsers always send on a `POST`, so
no web page can use them. They read no cookie: the only credential is the
code or token in the body, which a page on another site would already have
to know. The `Host` check and the Fetch Metadata guard apply to them too.

### HTML mail

HTML bodies are served for an iframe with a strict Content-Security-Policy
(`default-src 'none'; script-src 'none'`, no forms, no plugins) and the
`sandbox` directive. Remote content is blocked unless you click **Load
remote images** for one message. Images embedded in the mail (`cid:`) are
written into the HTML as `data:` URLs, so the frame makes no request to the
server for them; `img-src` allows only `data:` (and `https:`/`http:` after
**Load remote images**). Only PNG, JPEG, GIF and WebP are embedded, up to
10 MiB per message; SVG and every other type become an empty image.
Attachments are served with `sandbox` as well; only common image types are
shown inline, everything else is a download.

The sandbox allows the frame the app's origin (`allow-same-origin`) but
never scripts, in the iframe's attribute and in the response's own CSP,
which also applies when the URL is opened on its own. The web UI needs the
same origin to read the height of the mail and make the frame as tall as
it (up to 50,000 CSS pixels), so the message scrolls as one page. It reads
only the document's geometry, never its content. A mail longer than that
keeps the frame at the height of the visible area and scrolls inside it; a
mail whose own CSS sizes it by the frame's height (`100vh`) gets at least
that height and scrolls inside the frame for the rest. No script runs in the
mail: the sandbox has no `allow-scripts`, and `script-src 'none'` is a second
layer.
The accepted cost: if a browser bug ever ran script in the frame, it would
run with the app's origin and could use the API.

With the same origin, requests the mail itself makes to the server carry
the session cookie: an image on the app's own address (after **Load remote
images**, `https:` matches it) or a link to it. Nobody can read the
answers, but they would leave audit entries in your name, and some open
IMAP connections. These layers stop them:

- The server refuses `/api` requests by their
  [Fetch Metadata](https://developer.mozilla.org/en-US/docs/Glossary/Fetch_metadata_request_header)
  with `403`, before anything is done or logged: every request that is not
  a fetch of the app (an image, style, font, prefetch and so on), and every
  navigation (a link, a frame) except to the routes a browser opens:
  `GET /api/messages/{id}/html`, `…/raw`, `…/parts/{n}` and
  `/api/openapi.json`. A navigation to these routes is refused too when the
  browser marks it as coming from another site (`Sec-Fetch-Site`
  `cross-site` or `same-site`). Requests without these headers (scripts, API
  clients, and browsers over plain HTTP on any address other than
  `localhost`, see [Plain LAN access](#plain-lan-access)) are not affected.
- The server takes every link into the app out of the HTML before it serves
  it. Every `href` and `xlink:href` attribute, on every element, keeps its
  value only if the markup spells out, without character references, an
  `http:` or `https:` URL (or one starting with `//`) to a plain host name
  that is not one of the server's own (`ARCHIVUM_ALLOWED_HOSTS`, the host
  of `ARCHIVUM_PUBLIC_URL`, the request's `Host`; any port, either
  scheme), or a `mailto:` or `tel:` URL. Every other one gets `data-` in
  front of its name, so the element is no longer a link: relative links,
  in-page anchors, links to the archive's own address, IP-address forms
  other than a plain IPv4 address, internationalized host names,
  `javascript:`, `data:`, `vbscript:` and every other scheme. `ping`
  attributes and `<meta http-equiv>` get the prefix too. `attributeName`
  gets it as well, so SVG animations cannot set a link (they do not animate
  in mail). So do `rel`, `referrerpolicy`, `crossorigin`, `content`,
  `attributionsrc`, `browsingtopics` and `sharedstoragewritable`, on every
  element, and frame sources (below). A `<link>` in a mail therefore does nothing: no prerender,
  prefetch, preconnect, DNS prefetch or stylesheet. A `<meta>` sets
  nothing; the header's `charset=utf-8` takes precedence over a
  `<meta charset>`. The server's `Referrer-Policy: no-referrer` holds for
  link clicks and, after **Load remote images**, for `<img>` elements,
  which send neither `Referer` nor `Origin`. A mail with inline SVG or
  MathML loads no remote images at all (below). Images that a mail
  would load through CSS are never requested: in Playwright's Chromium 159
  and WebKit build 2388 (Playwright 1.65.1), a mask, which they load in
  CORS mode, sends the archive's origin in `Origin` even under
  `Referrer-Policy: no-referrer`, while a background sends neither
  `Referer` nor `Origin`; Chromium 156 (Playwright 1.64.1) still sent the
  origin in `Referer` with a background too.
  So in `style` attributes, in the SVG attributes that hold CSS (such as
  `fill` or `mask`) and in `<style>`, the server puts `data:,` in front of
  every URL in `url()` that is not a `data:` URL or a reference into the
  mail itself (`#…`). It also puts `_` before the parenthesis of every CSS
  function that is not on its list of functions that load nothing
  (colours, gradients, `calc()`, transforms and the like), so the browser
  ignores that declaration or rule. A mail with inline SVG or MathML never
  loads remote images, also after **Load remote images**: there the
  server's HTML parser and the browser can build different documents, so
  the server cannot know which CSS the browser applies. The server finds
  such a mail by the bytes `<svg` or `<math` anywhere in its HTML, in any
  case, without parsing it, and the web UI says why the images stay off.
  For any other mail, before it serves the message with **Load remote
  images**, the server parses the HTML as a browser does. It reads the CSS
  that applies there with a tokenizer that follows the CSS Syntax
  specification, escapes included. If it still finds such a URL or an
  unlisted function, no remote image is loaded for that message either.
  This holds as long as the server's HTML parser and CSS tokenizer read
  such mail as the browser does. This needs nothing
  to run in the browser, so it holds in every engine. Only the HTML sent to
  the browser for display is changed: the stored message file, `…/raw`,
  `…/parts/{n}` and exports stay byte for byte as archived. What you see:
  links into the archive's own address are not clickable, SVG `<use>` and
  SVG images whose `href` the rewrite renames (relative, into the archive,
  `data:` and so on) show nothing, and a mail's own `color-scheme` or
  `theme-color` `<meta>` has no effect. Images a mail sets through CSS
  (backgrounds, list bullets, border images) stay empty, also after
  **Load remote images**, and an element with a CSS mask from another
  address is not shown. A mail with inline SVG or MathML shows no remote
  images at all. The colours and the rest of the mail's CSS apply,
  except a declaration or rule that uses a CSS function the server does
  not know. External links work as before.
- In Chromium the web UI also cancels clicks, middle clicks and drags of such
  links (also inside open shadow roots) and of `javascript:`, `data:` and
  `vbscript:` links. It cancels every click, middle click and drag through an SVG `<use>` element, whatever the link
  points to: links through `<use>` do not work at all. The frame takes no
  clicks and no focus (it is `inert`) until this blocker is on the mail's
  document. The web UI installs it as soon as that document exists, before
  its `load`, so a remote image that never answers does not leave the mail
  unusable. The app's CSP (`frame-src 'self'`) lets no external page into
  the frame: a link that would open in the frame itself (`target="_self"`,
  or an SVG link, which ignores `<base target>`) shows the browser's error
  page there, except `about:blank`, which the CSP lets through and which
  shows an empty page. Whenever the frame leaves the mail's document, it is
  `inert` again until the blocker is on the next mail document, the error
  page or the empty page included. So Back (or Forward) to the mail is
  guarded like its first load, also while a remote image holds it. WebKit
  (Safari) does not run listeners that the web UI adds to the sandboxed
  frame's document: there, this layer does nothing, and the server's
  rewrite is what holds.

The server's rewrite and the web UI's layer have to see the links. A mail
can hide them in three ways: behind SVG `<use>`, which shows a copy of the
link in a tree the web UI cannot see into (cancelled as above), in a
declarative shadow root and in a `srcdoc` frame. Before it serves the HTML, the server neutralizes the last
two: declarative shadow roots (attributes whose names start with
`shadowroot` on `<template>`, such as `shadowrootmode="closed"`) and
frames (attributes whose names start with `src` on `<iframe>` and
`<frame>`, so `srcdoc` and `src`). It puts `data-` in front of these
attribute names, so the template stays an unrendered `<template>` and the
frame an empty page; their content is not shown. A frame's `src` would load
nothing under the CSP, but Chromium connects to its host before the CSP
blocks the navigation, which would tell the sender that the mail was
opened; renamed, the frame connects nowhere. The rename runs last, on the bytes as served (after the images are
inlined), and changes no other byte. It does not depend on where the tag
is, so the same text in a comment, a style or an attribute value gets the
prefix too. The link rewrite runs in the same pass and the same way. Other
ways to nest a document (an object with a `data` URL, `embed`, a `<meta>`
refresh) load nothing under the CSP. This was measured in Chromium and
WebKit; that they open no connection either (and that a renamed frame opens
none) was measured in Chromium only.

What remains:

- The context menu's "Open link in new tab" cannot be intercepted, but it
  only offers links the server kept, none of which points into the app. An
  external page can still send the browser on to the archive, as any
  website can. The server refuses navigations to the routes above that the
  browser marks as coming from another site (`Sec-Fetch-Site` `cross-site`
  or `same-site`), so a link in a mail that redirects back to the archive
  cannot open them, in every browser with Fetch Metadata (Chromium, Firefox,
  Safari 16.4 and later) when you open the archive over HTTPS or on
  `localhost`; Chromium would send the session cookie
  along, because the navigation began in the mail frame. Opening such an
  address directly (typed, a bookmark, the app's own links) still works.
- A link or redirect can still open the web UI itself (`/`, for example
  `/?m=<sha>`), which is not an `/api` route. Opening a message there writes
  the usual `message.open` and `message.html` entries in your name, as with
  any website that links to the archive; the sender has to know the stored
  message's SHA-256.
- Browsers send the Fetch Metadata headers only over HTTPS and to `localhost`
  (`127.0.0.1`, `::1`); browsers without Fetch Metadata (Safari before 16.4)
  send none. Without the headers the server cannot tell these requests apart.
  Over [plain LAN access](#plain-lan-access) (plain HTTP on any address other
  than `localhost`), after **Load remote images** an image in the mail can
  make such requests in every browser, and in Chromium a link in a mail that
  redirects back to the archive can open the routes above, with remote images
  loaded. In Safari before 16.4, after **Load remote images**, an image in
  the mail can make such requests over HTTPS too. Nobody can read the
  answers; they leave audit entries in your name.
- For a mail without inline SVG or MathML, whether its CSS can load an
  image is decided by the server's HTML parser and CSS tokenizer, which
  read such mail as Chromium does today, and by its list of CSS functions
  that load nothing. Inside SVG and MathML they are known to differ from
  Chromium, which is why such mail gets no remote images. If a browser
  later parses HTML or CSS outside SVG and MathML differently from the
  server, or lets a function on the server's list load an image, a mail
  written for that could again tell the sender the archive's origin after
  **Load remote images**, until the server follows.
- The accepted cost above: if a browser bug ever ran script in the frame,
  it would run with the app's origin.

What holds per engine: in Chromium and WebKit, the sandbox, the CSP, the
Fetch Metadata guard (over HTTPS or on `localhost` only; Safari 16.4 and
later) and the server's link rewrite;
in Chromium also the web UI's blocker and `inert` gate. In WebKit, a link
that would open in the frame itself leaves the frame on the mail instead of
showing an error page. Measured in Playwright's Chromium and Linux WebKit
(Playwright 1.64.1, as CI ran them then: Chromium headless shell 156, WebKit
27.2, build 2370). In both, `inert` on the
frame stops clicks into it, a `<meta>` refresh does not navigate the
sandboxed frame, and the frame's own `load` and the web UI's
`ResizeObserver` still size it. In WebKit, the web UI's `click`,
`auxclick` and `dragstart` listeners on the mail's document do not run, a
MathML `href` is a link, and an SVG link without `target` opens in a new
tab; in Chromium, MathML `href` is not a link and an SVG link without
`target` opens in the frame itself. Safari on macOS and iOS uses the same
engine but was not tested. Resource hints were measured in Playwright's
full Chromium 156.0.8078.4 with background networking on: the headless
shell never sends them, and the full Chromium sends a prerender in any
profile but a preconnect or DNS prefetch only in a persistent one. CSS
images were measured in Playwright's headless shell and full Chromium
156.0.8078.4; the headers of a CSS background and a CSS mask are checked by
the end-to-end tests in Playwright 1.65.1's headless shell and full Chromium
159.0.8154.6 and in its WebKit build 2388 (`web/e2e/css-images.spec.ts`).

### Login checks

Adding or changing an account makes the server connect to the IMAP host and
port given in the request, and every logged-in user can do this. So the
server does not connect to internal addresses: loopback, private and unique
local networks, link-local, `100.64.0.0/10` (Tailscale), multicast and
reserved ranges, also when written as IPv6 or behind NAT64. It checks the
address it is about to connect to, after the name lookup, for every
connection to an account's server: login checks, syncs, fills, folder lists
and the command line. `ARCHIVUM_IMAP_ALLOWED_NETWORKS` allows the addresses
you archive from.

Name single addresses rather than whole networks: `172.16.0.0/12`, for
example, would also open the archive's own database container to every user
with a login. What stays possible: the check's answer tells whether a name
has an internal address, though not which one (that is in the server log);
and an address that is public in form is not blocked, such as the host's own
public address or a device on your network with a public IPv6 address. Only
give logins to people you trust.

The same holds for a fill's folders, starting, switching on and resuming a
fill, and an account's folder list from the server. All these checks are
limited before they connect; a refused check answers `429` with
`Retry-After` and makes no connection:

- 20 checks per user and 60 per client address (IPv6: per `/64`) in 10
  minutes;
- 10 failed logins per IMAP server, port and user name in 10 minutes,
  whoever makes them, so the archive cannot be used to guess the password of
  someone else's mailbox. Every check that fails after the login was sent
  counts, also when the server drops the connection instead of answering.
  The folder list of a saved account, which uses its saved password, does
  not count, so nobody can block another user's folder list. The limit is
  kept per spelling of the host, port and user name: case, a trailing dot
  and the ways of writing one IP address count as one, but another name for
  the same server (a DNS alias, `localhost` for `127.0.0.1`, another address
  of the provider) or a user-name alias the server accepts gets its own 10
  failures. The limits per user and per address still apply to all of them;
- 2 checks at a time in all and 1 per user; a check waits for its turn at
  most 15 seconds (`Retry-After: 15`).

Each check takes at most a minute and reads at most 16 MiB (more with a
raised folder limit, see [IMAP limits](../guide/operations.md#imap-limits)). A
failed check answers with a fixed sentence and a code naming its category
(`imap_connect`, `imap_tls`, `imap_login`, `imap_timeout`, `imap_server`,
`imap_protocol`, `imap_limit`, `imap_blocked`). The IMAP server's own answer
and the network's error text (addresses, certificate names) go only to the
server log, never to the user, the web UI or alerts. One exception: the
error of a sync or fill that was blocked names the internal address, so that
you can allow it. Folder names, which the IMAP
server chooses (up to 1,024 bytes), still appear in stored run errors and
alerts, so a hostile server can put text there through a folder name.

## Health endpoints and alerts

While the web server starts (it waits for the migration lock, migrates and
checks the secret key), it already listens: `/healthz` answers `503` with
`{"status":"starting"}`, and every other request `503` with `Retry-After: 5`,
after the same Host check and headers as later. Nothing else is served
before the start is complete.

`/healthz/sync` needs no login, so that monitoring tools can use it. It names
no accounts, users or mail, only account IDs. Still, anyone who can reach the
server with an allowed host name learns how many accounts exist (roughly,
from the IDs), which ones fail to sync, and which ones are `paused` because
their customer group or the instance reached a
[storage limit](../guide/operations.md#storage-and-quotas). It does not say
which limit, nor any figure or group. The answer is cached for 15
seconds, so it cannot be used to load the database.

`/healthz/jobs` needs no login either. It gives only a status: `ok`, or
`degraded` with the names of the job kinds (for example `attachment_text`)
whose work for new mail has waited more than 30 minutes. It gives no counts
and names no messages, accounts or users. The answer is cached for 15
seconds. Counts are shown only to admins (`GET /api/status`) and in
`./archivum status`. Failed jobs record a short error code, never message content.

The alert webhook comes from the environment only, never from the web UI, so
users cannot make the server send requests to addresses of their choice.
There is no block of private addresses: ntfy or Gotify on the LAN is a main
use. The webhook URL and `ARCHIVUM_NOTIFY_WEBHOOK_AUTHORIZATION` are
secrets (topic names and tokens): they are never logged, and error messages
name only the scheme and host. Redirects are not followed, so the
authorization and the message never reach another host. A request times out
after 10 seconds and at most 4 KiB of the answer is read.

By default (`ARCHIVUM_NOTIFY_WEBHOOK_DETAIL=ids`) alerts name accounts,
recurring fills and customer groups by their ID only: no account, owner or
group names, no IMAP user names, no folder names and no error texts, and
their title and text are fixed text with IDs. The JSON entries have no field
that could hold such a value. Storage alerts carry the level, the group ID,
the bytes used, the quota and the percentage, in every mode.

With `ARCHIVUM_NOTIFY_WEBHOOK_DETAIL=full`, which sends customer data to
the receiver and is meant for receivers the operator runs, alerts name the
account, its owner, its ID and the last sync error (up to
200 characters). For an error from the IMAP server or the network, that is a
fixed sentence of its category, never the server's own text. Alerts about mail deleted on the server then name the account,
its owner and ID, the number of messages and the names of up to 20 folders,
never subjects, addresses or UIDs. Treat the receiver like `./archivum status`, which shows the same;
in either mode, on the public ntfy.sh server, use a protected topic or a long random one.

With `full`, names, mailboxes, errors and folder names in an alert are shown as literal
text in every receiver, so whoever controls them (a user, a mail server)
cannot add formatting, links or mentions to the alert, or forge a line.
In the `text` (Slack, Mattermost) and `content` (Discord) fields each value
is inline code, with backticks replaced and, in `text`, `&`, `<` and `>`
escaped; both fields are shortened by whole accounts, so every code span is
closed, and Discord is told to ping no one (`allowed_mentions`). Gotify is
told to show plain text (`extras`), and ntfy gets plain text with an always
encoded `Title` header. In every field, control characters, line and
paragraph separators and bidirectional controls in a value become spaces.
`accounts` holds the exact values.

## Alert mail

[Alert mail](../guide/email-alerts.md) goes to admins only: users with the
admin role, not locked, whose address was confirmed with a code mailed to
it. This is checked when the alert is queued and again when it is sent, so
an admin who was demoted, locked or removed meanwhile gets nothing, and
the mail goes to the address confirmed at that time. Account owners and
other members of a customer group never get alert mail; their requests to
`/api/profile/notifications` answer `403` before anything is looked up, so
nothing tells one group about another group's usage or state.

- **Content.** A mail names accounts, their owners and customer groups, with
  figures, times and a link to the web UI. It never contains error texts,
  IMAP user names, folder names, server names, subjects or addresses from
  mail, nor another admin's address. Names are plain text, with line
  breaks and control characters replaced, so a name cannot add a header or
  a line; a non-ASCII subject is encoded (RFC 2047). The queued jobs hold
  IDs, figures and levels only; the names are read when the mail is sent.
- **The relay** comes from the environment only (`ARCHIVUM_MAIL_URL`):
  no user input chooses a host or a sender. The connection is TLS from the
  start or upgraded with STARTTLS, which must be offered, with the relay's
  certificate verified; nothing is sent in the clear. Its password comes
  from a file that only its owner may read, outside the data directory,
  and is never logged; a password in the URL is refused.
- **The address.** An admin's address is checked as one mail address
  without control characters. Only a SHA-256 of the 6-character code is
  stored, bound to the user; a code is valid for 30 minutes and 5 tries, and
  at most 3 codes are sent per hour, so the form cannot be used to send
  mail to arbitrary addresses at any volume. A new address waits beside
  the confirmed one, which keeps getting alert mail until the new one's
  code is entered; setting, confirming, cancelling and removing an address
  are audited without the address. A relay that answers `5.1.x` to the
  address unconfirms it.
- **Logs** name the event and the user by ID, and the relay's answers by
  their code only, never their text or an address.
- **Processors.** The operator's relay and the admins' mailboxes process
  the account, owner and group names of the alerts. For a hosted instance
  this belongs in the data processing agreement, like the
  [logs](#operator-admin-and-customer-groups).

## Messages no longer on the server

Accounts that share a message store share one copy of a message
([Message storage](#message-storage)). Whether a message is gone from a
server is recorded per location, and each
user only sees the locations of their own and shared accounts: in the message view, in
**Only in archive** (`gone=1`), in the tag on list rows (`gone` in the
list JSON), and in the counts on the account page and in
`GET /api/status`. If Alice deletes a message that Bob also archived, Bob
cannot tell. The log reports counts and folder names, never subjects,
addresses or UIDs.

## The secret key

`ARCHIVUM_SECRET_KEY` encrypts the stored IMAP passwords and TOTP
secrets. Keep it outside the archive backup's location or protect both
equally. If it is lost, archived mail stays readable, but every account
needs its password again and every user with TOTP a new setup. If it leaks
together with the database, the IMAP passwords are exposed: change them at
the providers.

- **From a file.** `ARCHIVUM_SECRET_KEY_FILE` names a file that holds the
  key, preferred over the variable; both set is refused. The file has the
  rules of the archive key file: refused when group or others have any
  permission on it, when it is not a regular file, and when it lies inside
  the data directory. The error names the reason, never the key. Under
  Docker Compose it lies in `SECRET_KEY_DIR`, mounted read-only into the
  web server and the command-line container only.
- **Required.** The web server refuses to start without a key (exit code 4),
  before it listens or migrates.
- **Checked at start.** The database keeps a check value of the key,
  HMAC-SHA256 with the key over a fixed text, never the key. The web server
  refuses to start with another key (exit code 4), so a wrong key is noticed
  before anything is sealed with it, instead of later as passwords that no
  longer open. The message names two fingerprints, the first 8 bytes of the
  check values of the configured and of the expected key, never a key. On
  the first start of 1.6.0 there is no check value yet: if stored IMAP
  passwords, OAuth refresh tokens or TOTP secrets exist, the key must open at
  least one of up to 5 of each, otherwise the start is refused; then the
  check value is recorded.
  After an intended change of the key, `./archivum secret-key accept --yes` records
  the new one (audit log `instance.secret_key_accepted`, with both
  fingerprints); the passwords and TOTP secrets sealed with the old key must
  then be set again.
- **Not in other processes.** The worker gets no secret key under Docker
  Compose: it seals and opens nothing. The processes the app starts get
  none either: `pg_dump` and `pg_restore` only what the table above lists
  ([Backups without Docker](../guide/operations.md#backups-without-docker)),
  and the write check of the data directory that `./archivum migrate` runs as the
  container user (`prepare-data --check`) only the data directory and
  `PATH`, `TZ`, `LANG` and `LC_ALL`. No `ARCHIVUM_*`, `KEEPIA_ARCHIVE_*` or `MAIL_ARCHIVE_*` (the old names) or `PG*`
  variable of the app reaches a child process, apart from what it is given on purpose;
  that includes the setup token.

## Database encryption per account

An admin, the operator, or an account's owner when the account has a
message store of its own, can switch on **content encryption** for an
account (see [Encryption](../guide/accounts.md#encryption)). Its mail
content is then stored in PostgreSQL only sealed. It protects that content
in a copy of the database: a volume or its snapshots, a `pg_dump` taken
with other tools, a replica or WAL archive, and read access to the stored
tables by SQL, as long as the archive key is not with it.

It does not protect against anyone who controls the running instance (root
on its host, the process memory, a modified binary, the operator of a
hosted instance), as encryption at rest does not. Nor does it protect
against anyone who controls the running PostgreSQL server: root on its
host, its memory, a database superuser (who can change its logging
settings), an unencrypted connection to it, and the operator of a hosted
PostgreSQL. While the instance runs, it passes the plaintext of encrypted
accounts to PostgreSQL as statement parameters (see PostgreSQL's log under
[What stays readable](#what-stays-readable)). The web UI and the API show
the mail as before to everyone allowed to read it. An [offline
copy](#offline-copies) on a device is outside this encryption; a customer
group can rule out offline copies of its encrypted accounts.

- **What is sealed.** Of each message of the account: the subject, From,
  To, Cc, the attachment names, the Message-ID, In-Reply-To, References and
  the thread ID, a preview of the first 240 characters of the body, and the
  body text; of each attachment text, the file name and the text; of each
  envelope of the SMTP server, MAIL FROM, the recipients and HELO. Each value
  is sealed with AES-256-GCM under a key of its own, derived from the
  instance's content key, and bound to its table, column and row, so a value
  copied to another place does not open. The content key is stored wrapped
  under a data key of encryption at rest, which must be on; there is one
  content key per instance (a new one after `encryption rekey`). The message
  files are protected by encryption at rest. Next to the sealed values the
  database keeps keyed tags of the Message-IDs and of each envelope's
  sender and recipients (whole addresses, lower case).
  Users' own tags and notes are sealed too, all of them while the archive has a
  content key, whichever account the message is in.
- **Search.** Search, filters and conversations of an encrypted account run
  on tokens: a keyed HMAC-SHA256 of each word, and of each word beginning of
  3 to 24 characters in the short fields (subject, sender, recipients,
  attachment names), and keyed tags of the Message-IDs. Search therefore
  finds words and word beginnings, not parts of words, and a phrase finds
  the messages with all its words (see
  [Encrypted accounts](../guide/web-ui.md#encrypted-accounts)). Legal holds
  are not narrowed: their matching opens the sealed subject, addresses and
  attachment names and compares them as text, and needs the archive key.
  The index of an encrypted message or attachment holds at most 80,659 search
  terms. Beyond that, which takes something like a list of tens of thousands
  of different codes, the longest terms are left out and search does not find
  them. This also applies to older messages when encryption is switched on. A
  legal hold with search words counts such a message as a match whatever its
  text, if the filter's other conditions match. The same limit applies to the envelope
  of a journal report with thousands of recipients: `to:` may then not find
  all of them. [Access by address](#access-by-address) is not affected.
- **The switch.** Switching on seals new mail of the account at once and
  the existing mail in the background; switching off opens it again. An
  account on its customer group's message store first gets a store of its
  own: copies of the messages it shares with other accounts of the group.
  Only the account's owner switches off, in the web UI with the password
  (and a code with 2FA) and the account's name typed in, or the operator
  with `./archivum account encrypt NAME off --yes`; a customer group can lock
  switching off for its accounts. Every switch and every end of the
  background work is in the audit log (`account.encryption`,
  `account.encryption_done`, `group.encryption`). The sealed form protects
  the mail only from the switch on, and only while the account stays on:
  after a switch off the content is readable in the database again, and in
  every copy made from then on.
- **Legal holds during a switch.** The background work changes the form of
  rows (plaintext to sealed or back) while a hold's matching may run. The
  matching holds the **content form lock** (a PostgreSQL advisory lock)
  shared for its whole run, and each conversion batch takes it exclusively,
  so no row changes form during a matching and escapes both of its passes;
  two further checks catch a row that changed form once. If the dedicated
  connection that holds the lock breaks during a matching, the matching
  fails at its end: it does not record the hold as matched, and a deletion
  run or purge that started it stops. The matches already
  stored stay, and the hold keeps its whole scope, matched or not.
- **Loss.** The sealed content opens only with the content key, so without
  the archive key and every recovery key it is lost, as the message files
  are, backups included.

### What stays readable

Someone who reads the database of an instance with encrypted accounts, but
has no archive key, still sees:

- of every message: its SHA-256 (the row identity, also in file names, URLs
  and attestations), size, dates, whether it has attachments, its folders,
  flags and accounts, the UIDs of its locations, the fill or import it came
  with, and the versions of its text extraction and search index; for each
  attachment that text extraction looked at, its part number and the
  result (so how many attachments had text extracted, whether it failed,
  and whether its text was recognised from a scan); of each envelope, the
  client IP and the time received;
- account, user, group and folder names, and everything outside the mail
  content: users, shares, access by address (readers, addresses and periods),
  account settings (server, login, journal addresses), other settings, jobs, the
  audit log, retention rules, legal holds and deletion runs;
- the content of every account whose content encryption is off, and of an
  account being switched, the rows the background work has not converted
  yet;
- of users' own tags and notes: which user has some on which message, whether
  there is a note, when they were last changed and their size; in the change
  log for 70 days, and in the audit log for as long as it is kept, when each
  change was made and to which message, there also how many tags were added and
  removed and whether the note was set or removed; never a tag or a text;
- what the search tokens and tags show: which messages, across all
  encrypted accounts, share a word, or a word beginning in a short field;
  how often each token occurs; how many distinct words a message has; which
  messages share a Message-ID, a reply link or a thread; which envelopes
  name the same address; and the length of each sealed value. A token does
  not name its word, and the order and position of words are not stored.

The maintainer accepted these four risks:

1. **One token key per instance.** The tokens and tags are the same in
   every account and carry no salt per message. Whoever can send mail to
   an archived address or journal, and later reads a copy of the database,
   can find the message sent by its size and dates and so learn the token
   of every word in it: a message holding a dictionary maps most tokens of
   every encrypted message, in every account, back to their words, close to
   each message's set of words. With the Message-ID of a message sent or
   received, the same person finds its replies and thread. Only giving up
   search on sealed rows would close this.
2. **Search terms in the audit log and legal hold filters stay readable.**
   The audit log records each search with its terms, and a legal hold
   keeps its filter, name and reason, in plaintext. The audit log is
   append-only, and a hold's row stays after the hold is released.
3. **Copies in deduplicating groups.** A message that an account shares
   with other accounts of a deduplicating customer group stays readable in
   their copies, in the group's message store.
4. **Old plaintext from before the switch.** Switching on rewrites the rows;
   their earlier plaintext remains until its own retention ends:
   - in dead row versions and index entries until `VACUUM` reclaims them,
     and in the free space of the data files until it is reused (the app
     runs no `VACUUM FULL`);
   - in WAL segments until they are recycled, and in WAL archives,
     replicas and point-in-time copies as long as they are kept;
   - in the planner statistics (`pg_statistic`), which keep sampled
     values of every content column of `messages`, `attachment_texts`,
     `envelopes` and `message_annotations` (values up to about 1 KB: tags,
     short notes, subjects, addresses, Message-IDs, attachment names, short
     bodies and texts), until the next `ANALYZE` of the table;
   - in dumps, backups and volume snapshots made before;
   - in PostgreSQL server logs written while it logged statements with
     their parameters.

   For a database without it, take a backup after the background work has
   ended, restore it with `restore-dump` onto a new volume, and destroy the
   old volume, its snapshots, the older backups, and the WAL archives,
   replicas and server logs from before (see
   [A clean volume](../guide/operations.md#a-clean-volume)).

**The application log.** The SMTP server's log lines about each mail
(received, deferred, refused or not stored) name the envelope's sender and
recipients and the client's IP address, for encrypted accounts too, also
after the switch. They are written at the levels Info, Warn and Error, so
a lower log level does not remove them all. Keep the application log, and
its copies in a log collector, under the same protection as the database.

**PostgreSQL's log.** The background work, the write paths, the snippets
of search results and the matching of legal holds pass the plaintext of
encrypted accounts to PostgreSQL as statement parameters. The bundled
`docker-compose.yml` starts PostgreSQL with `log_parameter_max_length=0`
and `log_parameter_max_length_on_error=0`, so its log never shows
parameters. On another PostgreSQL server, set both to 0.
`log_parameter_max_length_on_error` must be 0 in any case (it is by
default): otherwise the log shows the parameters of every failing
statement. With `log_parameter_max_length` left as it is (by default, the
parameters in full), statement logging must stay off: `log_statement`
other than `none`, a `log_min_duration_statement` of 0 or more (the
slow-query log), a `log_min_duration_sample` of 0 or more with a
`log_statement_sample_rate` above 0, or a `log_transaction_sample_rate`
above 0 writes statements with their parameters, and so decrypted text,
to the log. `./archivum status` warns about it while an account is encrypted or
being switched, and `./archivum account encrypt NAME on` warns when it switches
one on.

## The archive key

Encryption at rest protects the message files on disks, volume snapshots
and copies of the data directory, while the archive key is kept apart from
them. It does not protect against anyone who controls the running
instance: root on the host, the process memory, a modified binary, and the
operator of a hosted instance, who holds the key. The format and the key
hierarchy are in [Architecture](../development/architecture.md#encryption-at-rest).

- **Hierarchy.** The archive key (`ARCHIVUM_ARCHIVE_KEY_FILE`, 32 random
  bytes) and every recovery key open the keyring; the keyring holds the data
  keys, and each file is encrypted under a key derived from a data key and a
  random salt. The keyring is kept twice, as `data/keys/keyring` and in the
  database, both copies wrapped under the archive and recovery keys, so
  either one is safe in a backup and enough, with a key, to recover.
- **Custody.** The operator holds one archive key per instance. The app
  never stores it and refuses it inside the data directory, when the group
  or others can read its file, and when it equals `ARCHIVUM_SECRET_KEY`.
  Keep the key file and the recovery key that `encryption keygen` prints
  apart from the data directory, its snapshots and its backups.
- **New instances.** A new instance (no user, no message, no state of
  encryption at rest recorded yet) turns encryption at rest on at its first
  start, before anything is archived, and refuses to start without an
  archive key (exit code 4). Without a keyring file it creates one with a
  slot for the configured archive key alone; add a recovery key with
  `./archivum encryption add-key`. `ARCHIVUM_ENCRYPTION_AT_SETUP=off` starts a
  new instance without encryption: for test instances only, never for a
  customer's; `./archivum status` says so.
- **Loss.** Without the archive key and every recovery key, no encrypted
  message file can be read, nor the sealed content of
  [encrypted accounts](#database-encryption-per-account), backups included.
- **Start.** While encryption is on, every command that reads or writes
  message files refuses to start without a key that opens the keyring;
  `verify` starts, checks the attestations and then stops with the reason.
  There is no locked mode. The key stays in the process's memory while it
  runs.
- **What stays readable (accepted).** The SHA-256 of each message's
  plaintext is its identity in the database, the file names, the URLs and
  the attestation leaves: someone who holds an exact copy of a message can
  confirm that the archive holds it too. File sizes and dates stay visible.
  Encryption at rest does not encrypt the database (see the table above);
  the mail content of an account is sealed there only with
  [content encryption](#database-encryption-per-account), and
  [What stays readable](#what-stays-readable) lists what remains. Audit
  entries stay readable also later, because the log is append-only.
- **Corrupt files.** A plaintext message file whose content no longer
  matches its name is never encrypted by `encryption enable`: it stays
  plaintext, in `messages/` or in `orphans/`, until it is replaced from a
  backup or deleted.
- **Old plaintext.** After an existing archive is switched to encryption,
  its earlier plaintext can survive in unlinked files and free space of the
  disk, in older snapshots and in backups made before. For a clean state,
  restore an encrypted backup onto a new volume and destroy the old one.

## The attestation key

Attestations are signed with a key set, by default in
`ARCHIVUM_DATA_DIR/attest/signing.key` (mode 0600; a key file that the
group or others can read is refused): an Ed25519 key and, in a key set
created by version 1.8.0 or newer, an ML-DSA-65 key (FIPS 204, a
post-quantum signature). Its public keys are in `attest/signing.pub`, the
Ed25519 key first, its ML-DSA-65 partner right after it.

With such a hybrid key set, every attestation and the `STATEMENT.txt` of a
[GoBD export](./cli.md#export-format-gobd) carry both signatures over the
same text, which names both public keys (format 2). A check accepts one only
if both signatures are valid and the key set is trusted. An Ed25519 key that
has an ML-DSA-65 partner never vouches alone: a text signed with that key
only is refused, also when the set is retired, so whoever breaks Ed25519
cannot forge an Ed25519-only attestation or statement under it. Each
attestation names the SHA-256 of the previous one, so the signatures of a
format 2 attestation also cover every attestation before it; a statement is
covered by its own signatures only. Once a chain has a format 2
attestation, a later Ed25519-only one is reported. Checking format 2 needs
version 1.8.0 or newer; older versions refuse it with an error
instead of skipping it.

A key set from before 1.8.0 holds the Ed25519 key only and keeps signing
with it alone until `./archivum attest keygen --rotate`. Run `./archivum attest` right
after the rotation: its post-quantum signatures then cover the whole chain
so far. The retired Ed25519-only set stays trusted in
`attest/retired-keys.pem` and still accepts Ed25519-only signatures, so a
chain or an export that contains no format 2 attestation, such as a copy
that ends before the first one, is protected by Ed25519 alone. Keep an
off-host copy of the chain that includes the first format 2 attestation and
compare against it.

The key file lies in the data directory, so `backup`, every copy of the
data directory and anyone with access to it has the private keys. Someone
who can change the database, the files and has the keys can rewrite the
chain on the host. The evidence therefore rests on copies kept elsewhere,
not on the keys staying secret: copy the whole `attest/signing.pub` off the
host after `attest keygen` and after every rotation (its Ed25519 block alone
would count as an Ed25519-only key set), and `attest/attestations.jsonl`
(ideally with `attest/leaves/`) regularly, to a place the archive host
cannot write. To keep the keys out of the data directory, point
`ARCHIVUM_ATTEST_KEY_FILE` at a separate mount.

If a key is lost or may be known to others, run
`./archivum attest keygen --rotate`: the current key set, Ed25519-only or hybrid,
stays trusted for older attestations through `attest/retired-keys.pem`,
newer ones are signed with a new hybrid key set.

Check against the copies with `./archivum attest check --file COPY --public-key
COPY-OF-signing.pub`; `--public-key` trusts only the key sets given, not the
ones on the host. Two files that pair one key differently are refused. What
this proves and what not, and the operator steps, are in
[Tamper evidence](../guide/tamper-evidence.md).

## Reporting a vulnerability

Report security problems privately, with GitHub's private vulnerability
reporting: the repository's Security tab, "Report a vulnerability"
(<https://github.com/pklnx/archivum/security/advisories/new>). Never report
them in a public issue, discussion or pull request. The maintainer reads the
report privately; an accepted report becomes a draft security advisory,
which is not public. The fix is prepared privately and published with the
release that contains it; then the maintainer publishes the advisory.
Details, the supported versions and the scope are in
[`SECURITY.md`](https://github.com/pklnx/archivum/blob/main/SECURITY.md).
