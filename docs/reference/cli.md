# Command line

The command line is the operator's tool. It runs on the instance's host,
which users do not reach; users ask the operator for anything on this page
and do the rest in the web UI. The commands that change
users or accounts (`user …`, `account …`, including fills and purges),
retention rules, holds and deletion runs, `jobs retry`, and `import`,
`export`, `backup` and `audit` leave an entry in the
[audit log](../guide/audit-log.md#the-fields); `migrate`, `reindex`,
`attest` and `attest keygen`, the [`encryption`](#encryption) commands,
`decrypt`, `seal-stream`, `unseal-stream`, `restore-dump`, `device-feed reset` and `export verify`,
`sync`, `verify`, `status`, `notify test`, `notify mail-test` and the list commands do not.

With Docker Compose, run every command through the wrapper, for example
`./archivum status`. The binary itself is called `archivum`; the image also
has it under its old names `keepia-archive` and `mail-archive`, and `./ka`
and `./ma` run `./archivum`, all until 2.0. Every command has `--help`.

## Setup

| Command | Purpose |
|---|---|
| `migrate` (or `migrate up`) | Create or upgrade the database schema. With `./archivum`, it also creates the data directory and makes it writable for the container. On a database created by the `postgres:18-alpine` image (26.10-6 and earlier), it first rebuilds all database indexes once; until then the other commands that use the database (`serve` included, `migrate status` excepted) refuse to run. This index rebuild is not [`reindex`](#archive), which extracts message text for search. Waits for another running `migrate` or a starting `serve` or `worker`, and after a killed `migrate` for goose's migration lock; see below. While migrations are pending, the other commands that use the database refuse with exit code `4` (`backup` and `status` only warn), and so do `serve` and `worker` unless `ARCHIVUM_MIGRATE_ON_START=on` lets them migrate at start. A failed migration is rolled back and ends `migrate` with exit code `3`. Unlike a start, `migrate` also runs a migration again whose failure was recorded (see [When a migration fails](../guide/operations.md#when-a-migration-fails)). Like `serve` and `worker`, it refuses with exit code `4` an empty database (no migration applied) while the data directory holds messages: such a database is not this archive's, most likely after a renamed Compose project or volume ([Rename the Compose project](../guide/operations.md#rename-the-compose-project)); `restore-dump` loads a backup into it. `migrate status` only reads and is not refused. |
| `migrate status` | Show applied and pending migrations. Does not wait for a running migration. |
| `migrate down --yes` | Roll back the latest migration. Usually deletes data; for development. Waits for another running `migrate`, also during its one-time index rebuild, and, like `migrate`, for goose's migration lock. Refuses, like the other commands, while no `migrate` has done that rebuild. |
| `keygen` | Print a random secret key for `ARCHIVUM_SECRET_KEY` or `ARCHIVUM_SECRET_KEY_FILE` (not the attestation key, see [`attest keygen`](#attest)). |
| `secret-key accept --yes` | Make the configured secret key the instance's key after an intended change, so that `serve` starts with it. See [below](#secret-key). |
| `setup token` | Print a new setup token (256 random bits, base64url) for `ARCHIVUM_SETUP_TOKEN_FILE`; it stores nothing. See [below](#setup-token). |

### migrate

Two `./archivum migrate` (or `migrate down`) runs at the same time wait for each
other: the second prints `another migrate is running; waiting for it` and
starts once the first is done, also after a long index rebuild. Ctrl-C stops
the wait, at once as a rule; if the database server cannot be reached at that
moment, the command needs up to 15 seconds to end, and further Ctrl-C does
nothing meanwhile. The lock covers the whole command: for `migrate`, the
index rebuild, the migrations, the audit log partitions and the password
upgrade; for `migrate down`, its index rebuild check, the audit log
partitions and the rollback. `./archivum migrate status` and `./archivum backup` do not
wait for a running migration; a backup taken meanwhile records the last
committed migration (see [Backups](../guide/operations.md#backups)).

If a `migrate` is killed (SIGKILL, a crashed container) during a long
migration statement, the server ends that statement about 10 seconds after
the process died, or about 2 minutes after its host vanished (over a TCP
connection), with PostgreSQL 14 or later on Linux, as in the bundled image.
Until then the statement still holds goose's migration lock, and the next
`migrate` or `migrate down` waits for it and says so:
`waiting for goose's migration lock, held by database backend 12345 (active for 3m12s): ...`.
The wait has no time limit; Ctrl-C stops it (same 15 second limit). If no
`migrate` runs anywhere, the message names the `pg_cancel_backend` and
`pg_terminate_backend` calls that stop the holder. Statements of the killed
command outside goose's lock (the index rebuild, the audit log partitions,
the password upgrade) are not waited for: within those 10 seconds a new
command can start next to such a statement.

`serve` and `worker` take the same lock when they start, until they have
checked the schema (see [Start-up migrations](../guide/operations.md#start-up-migrations)):
a start waits for a running `migrate`, and `migrate` waits for a start
that migrates. A web server that is already running is not covered: it
neither waits for nor blocks a migration, so stop it before `./archivum migrate`
when the release notes say so (see [Upgrades](../guide/operations.md#upgrades)).

### secret-key

The database keeps a check value of the secret key (HMAC-SHA256 with the
key, never the key). `serve` refuses to start, with exit code `4`, without a
key and with another key than the one recorded, and names the fingerprints
of both, never a key. On the first start of 1.6.0 nothing is recorded yet:
the key must open at least one of the stored IMAP passwords, OAuth refresh
tokens and TOTP secrets it tries (up to 5 of each), if there are any, and is then recorded. See
[The secret key](./security.md#the-secret-key).

`secret-key accept` prints how many of the stored IMAP passwords, OAuth
refresh tokens and TOTP secrets it tried open with the configured key; with
`--yes` it records the key as the instance's (audit log
`instance.secret_key_accepted`, with the fingerprints of the old and the new
key). Those that do not open must be set again: `account set-password`,
`user reset-2fa`, and a new sign-in of the Microsoft and Google accounts. Without `--yes` it
changes nothing.

Every refusal of the secret key ends a command with exit code `4`: both
`ARCHIVUM_SECRET_KEY_FILE` and `ARCHIVUM_SECRET_KEY` set, a key file
that group or others may access, that is not a regular file or lies inside
the data directory, and a key that is not 32 bytes of base64.

### setup token

A new instance can get its first admin from a setup link instead of
`user add` (see [Start from configuration](../guide/getting-started.md#start-from-configuration)).
`setup token` prints a token; put it into the file that
`ARCHIVUM_SETUP_TOKEN_FILE` names (Compose: `secret-key/setup.token`,
owned by UID 65532, mode 0400) and start the web server. While no user
exists, it stores the token's SHA-256 and logs `waiting for the first admin`
with the link's form, never the token; the link
`ARCHIVUM_PUBLIC_URL/#setup=<token>` then creates the first admin, once,
within 7 days of the first start with that token. A start with another
token starts a new window; a start without one revokes the stored one.
Once a first user exists, also one from `user add`, no token works again.
`status` shows the state in its `setup:` line: waiting with the end of the
window, expired, or complete with its time.

## Encryption

The archive key, the keyring, and turning encryption at rest on and off.
With encryption on, every message file is stored encrypted as
`<sha256>.enc`, and [`backup`](#archive) encrypts the database dump
(`*.dump.enc`). `keygen`, `status` and `decrypt` need no database; the other
commands do. None of them leaves an audit log entry. How to switch an archive: [Encryption at rest](../guide/operations.md#encryption-at-rest).
Format and key hierarchy: [Architecture](../development/architecture.md#encryption-at-rest).

| Command | Purpose |
|---|---|
| `encryption keygen [--key-file PATH] [--no-recovery]` | Create a new archive key in `--key-file` (default `ARCHIVUM_ARCHIVE_KEY_FILE`, mode 0400), the keyring `data/keys/keyring` with a new data key, and a recovery key, printed once. The key file must lie outside the data directory, also under another path to it; an existing key file or keyring is never replaced, also when two `keygen` run at once. On a failure nothing is left behind, so a rerun starts afresh. `./archivum encryption keygen` runs it in a one-off container with the keys directory (`ARCHIVE_KEY_DIR`, default `./keys`) writable and writes `keys/archive.key`, owned by the container user; every other service mounts that directory read-only. With `./archivum`, `--key-file` must lie in `/keys`, or the key would be lost with the container. Then set `ARCHIVUM_ARCHIVE_KEY_FILE=/keys/archive.key` in `.env`. |
| `encryption add-key [--label TEXT]` | Add a new key to the keyring and print it once, as another recovery key. The configured archive key must open the keyring. Like `remove-key` and `rotate-key`, it first reconciles the keyring file with its copy in the database (the newer generation decides the slots), so a key added to a file restored from an older backup is not lost to the newer copy. The web server and the worker may keep running; it refuses while `enable`, `disable` or `rekey` runs. |
| `encryption remove-key FINGERPRINT` | Remove a key's slot. The configured archive key (replace it with `rotate-key`) and the last slot cannot be removed. A removed key still opens older copies of the keyring, such as those in backups, and through their keyring key also the current keyring: after a key leaked, run `rekey` afterwards. |
| `encryption rotate-key --new-key-file PATH [--replace FINGERPRINT]` | Replace an archive key: write a new one to `--new-key-file` (mode 0400, never replacing a file, outside the data directory) and replace one slot with a slot for it, labelled `archive key`, under the same keyring key: the configured key's slot, or the one `--replace` names (an unknown fingerprint is refused). Without `--replace` it refuses, changing nothing, when the configured key's slot is not labelled `archive key` (a recovery key is configured); `--replace` chooses, also with the configured key's own fingerprint. Only that slot goes; every other slot stays, and the command prints the slots that exist afterwards, with a warning when the replaced slot is not an archive key's or the configured key is a recovery key, and a note when no recovery key remains. No message file is re-encrypted, and the web server and the worker may keep running. Then set `ARCHIVUM_ARCHIVE_KEY_FILE` to the new file. For a routine rotation, and for a lost archive key: configure a recovery key and pass `--replace` with the lost key's fingerprint; the recovery key keeps its slot. After a leak, or a lost key that may have been stolen, run `rekey` afterwards. `./archivum` runs it with the keys directory writable; `--new-key-file` must lie in `/keys`. |
| `encryption rekey [--keep-key-file FILE]... [--no-recovery]` | Create a new data key and a new keyring key, then re-encrypt every message file (also those in `orphans/`) under the new data key, under the same rules as `enable`: offline, resumable, the old data key deleted only after a full pass from the start finds no file naming it. A new keyring key can only be wrapped for keys at hand: it keeps the configured archive key's slot and that of each key given with `--keep-key-file` (checked like the key file: owner only, outside the data directory; it must open the keyring), adds a new recovery key (unless `--no-recovery`), and **drops every other slot**, recovery keys included, listing them. The new recovery key is printed as soon as its slot is recorded, before the first file is converted. A resumed run lists the slots. Each file is re-encrypted into `tmp/`, read back, checked against its SHA-256 and put in place by an atomic `rename`. A file that cannot be decrypted stays as it is and is listed, and its data key stays. Needs encryption on. A key whose slot was removed before opens neither the new keyring nor the new data key. With [content encryption](#accounts) in use, it also creates a new content key under the new data key before the old data key is deleted, and the worker seals the content of every encrypted account again under it (`status` shows `resealing under the new content key`); users' own tags and notes are sealed under it at once; an old content key is retired once no message uses it any more, so an old data key with an old copy of the database opens no content written afterwards. |
| `encryption enable` | Encrypt every message file (also those in `orphans/`) and turn encryption at rest on; afterwards every new file is stored encrypted. Needs the keyring and the archive key. Runs in the foreground and only while nothing writes message files: it refuses, naming what runs, while `serve`, `worker`, `sync`, `import`, `account fill` or `reindex` runs, and while verify, a retention sweep or a purge holds the blob lock. Prints the percentage, files per second and the time left. Interrupted, it resumes when run again; until it has finished, the commands that write message files refuse to start. On an empty archive it only turns encryption on. Plaintext files whose content does not match their name stay as they are and are listed. |
| `encryption disable` | Decrypt every message file and turn encryption at rest off, under the same rules as `enable`; run while `enable` is unfinished, it turns back. Encrypted files that cannot be decrypted are moved to `orphans/<time>/` and listed. The keyring stays. Needed before going back to a version below 1.5.0. Refused, changing nothing, while an account's [content encryption](#accounts) is not off, while sealed content exists, and while a customer group's encryption default is on (`group set-encryption NAME --default off`); otherwise the content keys are retired and users' own tags and notes unsealed; one that does not open stops the command, which names it. |
| `encryption status` | Show the keyring (archive id, generation, data keys, slots with fingerprint, creation time and label) and whether the configured archive key opens it; exits non-zero when it does not. Never prints a key. |
| `seal-stream [--keyring PATH]` | Encrypt standard input to standard output in the format of encrypted backups, under the current data key of the keyring (default `data/keys/keyring`), with the archive key. `./archivum backup` pipes `pg_dump` through it. Refuses empty input. Its output is complete only when it succeeds; it cannot tell a failed producer's end from a good one, so discard its output when the producer fails. |
| `unseal-stream [--keyring PATH]` | Decrypt an encrypted backup from standard input to standard output, with the archive key; the data key is looked up in `--keyring` (the keyring copy next to the dump), then in `data/keys/keyring`. Only authenticated data is written: a damaged or cut backup stops it with an error before the end of its output, so that `pg_restore --single-transaction --exit-on-error` behind it fails and changes nothing. `restore-dump` uses it. |
| `decrypt FILE [--out PATH] [--sha HASH] [--keyring PATH]` | Decrypt an encrypted message file or backup offline, with the archive key (or a recovery key in `ARCHIVUM_ARCHIVE_KEY`) and the keyring (default `data/keys/keyring`), to stdout or a new file `--out`. A message file is bound to its SHA-256, taken from the name `<sha256>.enc` or from `--sha`. Only authenticated data is written; on an error the command exits non-zero and `--out` is not created. |

Without the archive key and every recovery key, nothing encrypted can be
recovered, backups included. Keep the recovery key offline, apart from the
host and the backups, and back up the key file apart from `data/`. Two
commands that change the keyring at the same time do not both run: the
second refuses until the first is done.

While encryption is on, `serve`, `worker`, `sync`, `import`, `account fill`,
`reindex`, `export` and `backup` refuse to start without a key that opens
the keyring (a dump is never written in plaintext while encryption is on),
and `verify` checks the attestations and then stops with the reason;
`migrate`, `status`, the user, group, auditor and account commands and
`attest` work without it, apart from the commands that open the content
keys of [content encryption](#accounts) to match or count sealed messages:
`hold add`, `retention preview`, `retention show`, `retention confirm`,
`account purge` and `account fill NAME` need the archive key while
encryption is on, as `export` does, and so does the first `account
encrypt NAME on`, which creates the content key. While an encryption change is unfinished, the commands that
write message files refuse to start and say which `encryption` command
finishes it. A process that writes message files stops with an error (and
Compose restarts it) when the database connection holding its writers lock
fails or the encryption state changes under it; an SMTP delivery in that
moment gets `451`. At start they also reconcile the keyring file with its
copy in the database: a missing file is rebuilt, the newer copy is written
to the older one, and the data keys of both are kept.

## Users

Users log in to the web UI. Names are lowercase (`a-z`, `0-9`, `.`, `-`,
`_`); `Admin` and `admin` are the same user. Passwords need at least 12
characters and are prompted twice, or read once from stdin with
`--password-stdin`.

| Command | Purpose |
|---|---|
| `user add NAME` | Create a user. `--admin` for an admin (admins manage users in the web UI; they do not see other users' mail, but they see everyone's [audit log](../guide/audit-log.md)). `--group GROUP` names the user's [customer group](#groups); needed while several groups exist, otherwise the user joins the only one. `--auditor` creates an [auditor](#auditors) instead: its password is generated and printed once, to be changed at the first login (no `--password-stdin`); never with `--admin`, and never the first user. |
| `user list` | List users with group, role (`user`, `admin` or `auditor`), state (active, locked, must change password), number of accounts, passkeys and active API keys, and last login. |
| `user set-group NAME GROUP` | Move the user, with the accounts they own, into another customer group. Ends every share that would cross groups and revokes every [auditor grant](#auditors) of the user, as auditor or as owner, that would cross groups (the auditor's sessions on it end), and ends every entry of [access by address](#access-by-address) that would cross groups; prints each one. Refused, changing nothing, while one of the user's accounts uses its group's message store or shares a message row with another store; see [Deduplication](../guide/users.md#deduplication). |
| `user set-password NAME` | Set a new password. Ends the user's sessions. Signs out the user's [devices](./api.md#devices-native-clients). |
| `user reset-password NAME` | Generate a password, print it once; the user must change it at the next login. Ends the user's sessions, removes their passkeys and revokes their [API keys](./api.md#api-keys) (`--keep-passkeys` and `--keep-api-keys` keep them). Signs out the user's [devices](./api.md#devices-native-clients), also with `--keep-api-keys`. |
| `user remove-passkeys NAME` | Remove all passkeys of a user, for example after a lost device. Ends the user's sessions. Signs out the user's [devices](./api.md#devices-native-clients). |
| `user api-keys NAME` | List a user's API keys: name, last characters, scopes, created, expires, last used, state. Keys are created in the web UI's profile, never on the command line: that needs the second factor. |
| `user revoke-api-keys NAME` | Revoke all API keys of a user, for example when no admin can log in. |
| `user reset-2fa NAME` | Turn off the user's 2FA, for example after a lost phone. Ends the user's sessions; admins set it up again at the next login. Signs out the user's [devices](./api.md#devices-native-clients). |
| `user promote NAME`, `user demote NAME` | Grant or take away the admin role. |
| `user lock NAME`, `user unlock NAME` | Stop a user from logging in, or allow it again. Locking ends the user's sessions. The user's [devices](./api.md#devices-native-clients) stop working until unlocked. It does not stop the [SMTP secrets and journal addresses](#smtp-secrets) of the user's smtp accounts: the mail server keeps delivering. `user lock` names each smtp account with usable secrets or journal addresses and the command that rotates them. |
| `user separate NAME` | Give each account the user owns that uses its group's message store a store of its own (the store switch), so that the user can then move to another group (`user set-group`). New mail goes to the account's store at once; a background job moves each message only that account holds into its store, keeping its archive number, and copies each message it shares with other accounts of the group. No message is deleted; a moved message's old file is removed after `ARCHIVUM_RETENTION_FILE_GRACE`. `status` shows the progress. Audited per account as `account.storage_separate`. See [Separate storage](../guide/users.md#separate-storage). |
| `user remove NAME` | Delete the user. Refused while the user owns accounts, also removed ones; hand them over with `account move` first. An auditor's unrevoked grants are revoked first and printed; they stay in their owners' lists as history. The user's [devices](./api.md#devices-native-clients) and their entries of [access by address](#access-by-address) are deleted, and so are the user's own tags and notes. |

The last admin who can log in cannot be locked, removed or demoted. Admins
can do the same in the web UI; see [Users](../guide/users.md).

### Groups

[Customer groups](../guide/users.md#customer-groups) separate the customers of a
shared instance. Every user belongs to one; an instance starts with
`Default`. Group names have 1 to 100 characters and are unique regardless of
case; commands find a group by its name in any case.

| Command | Purpose |
|---|---|
| `group add NAME` | Create a group. `--deduplicate`: its accounts share one copy of a message they all archived; without it (the default) each account stores its own. See [Deduplication](../guide/users.md#deduplication). Audited as `group.add` with the setting. |
| `group set-deduplicate NAME on\|off [--yes]` | Change the setting before the group's first account. Refused once an account has entered the group (the setting is then fixed, also after all accounts left). For a group that waits for its choice (`waiting`), it makes the choice, fixed when made: `on` keeps one shared copy and changes nothing else; `off` prints its estimate (the group's accounts, the messages several of them hold, and the copies and bytes the [storage split](#storage-split) then writes) and changes nothing, and with `--yes` gives every account of the group its own message store and starts the split in the background. See [Waiting groups](../guide/users.md#waiting-groups). Audited as `group.deduplicate` (with `waiting` for a choice). |
| `group set-encryption NAME [--default on\|off] [--lock on\|off] [--no-offline-copies on\|off]` | Set a group's [content encryption](#accounts) settings; give at least one. `--default on`: accounts created from then on for the group's users start with content encryption on, on a message store of their own and with nothing to convert; existing accounts, accounts without an owner and accounts adopted later keep their state. It needs encryption at rest on and creates the first content key (with the archive key); `encryption disable` refuses while it is on. `--lock on`: switching content encryption off is refused for every account of the group's users, in the web UI, the API and `account encrypt`; it neither switches accounts on nor stops a switch off that already runs (those accounts are named). `--no-offline-copies on`: apps on a device cannot keep a copy of the group's encrypted accounts, also while encryption is being switched on or off; copies that exist are deleted at the device's next check, and reading online stays possible. Each setting changed is audited as `group.encryption` with `setting`, `from` and `to`. |
| `group list` | List groups with their number of users, the accounts those users own (removed ones too), their deduplication setting (`DEDUPLICATE`: `on`, `off`, with `(fixed)` once an account has entered the group, or `waiting` for a group that had accounts before message stores existed), their storage quota (`QUOTA`), the storage they use (`USED`, as in [`usage`](#usage); `-` before the first snapshot), their quota state (`STATE`), when each was created, and their encryption default (`ENC-DEFAULT`), lock (`ENC-LOCK`) and whether offline copies of their encrypted accounts are ruled out (`NO-OFFLINE`), `on` or `off` (see `group set-encryption`). |
| `group set-quota NAME SIZE\|none` | Set a group's storage quota in message bytes, each stored copy counted once, like `50GiB`, `500GB` or `2TiB`; `none` removes it. Refused above the instance quota (`ARCHIVUM_STORAGE_QUOTA`). Takes effect within 10 seconds. Audited as `group.quota` with the old and new value in bytes. See [Storage and quotas](../guide/operations.md#storage-and-quotas). |
| `group rename NAME NEW-NAME` | Rename a group. |
| `group remove NAME` | Remove a group. Refused while it has users, while a legal hold names it (also a released one), and for the last group. |

### Auditors

An auditor (a tax advisor or tax auditor) reads only what an owner of its
customer group grants it: some of the owner's accounts and folders, an
optional message period, for a limited time; see
[Security](./security.md#login). Owners create and extend grants in the web UI;
the command line lists and revokes them. A tax advisor who audits two
customers gets one auditor login per group.

| Command | Purpose |
|---|---|
| `auditor list` | List every grant, ended ones too, newest first: ID, the group, owner and auditor (`-` once the auditor was removed), label, start, end, and the state: `active`, `scheduled`, `expired`, `suspended` (the owner or the auditor is locked) or `revoked` with its reason. |
| `auditor revoke ID` | Revoke a grant at once; the auditor's sessions on it end. Recorded as `auditor.revoke` with reason `operator`. A revocation is final. |

## Accounts

| Command | Purpose |
|---|---|
| `account add NAME` | Add an account. Flags: `--host` and `--username` (required), `--port`, `--tls tls\|starttls\|none` (default `tls`), `--include FOLDER`, `--exclude FOLDER` (repeatable), `--password-stdin`, `--skip-check`. The login is checked before saving unless `--skip-check` is set. A server in your own network must be allowed by the operator first, see [Login checks](./security.md#login-checks). |
| `account add-smtp NAME --address ADDRESS` | Add an smtp account that receives copies of every message from a mail server (`--address` repeatable, at least one). An address has no `+`: the part after `+` encodes the original recipient. See [Journaling with Postfix](../guide/journaling.md). |
| `account smtp-addresses NAME` | Show the addresses of an smtp account; `--add ADDRESS` and `--remove ADDRESS` (repeatable) change them. An address belongs to one account; the account keeps at least one. |
| `account smtp-secret NAME` | List, create or revoke the [SMTP secrets](#smtp-secrets) a mail server logs in with, and the journal addresses Exchange Online delivers to. |
| `account fill NAME --host HOST --username USER` | Copy an IMAP mailbox into an smtp account, into its folder `JOURNAL`: the mail from before journaling, once up to a cut-off or, with `--keep-running`, recurring. See below. |
| `account list` | List accounts with owner, the owner's group, server, login, state (enabled, disabled, removed, removed (being deleted), import), folder filters and content encryption (`ENCRYPTION`: `off`, `enabling`, `on`, `disabling`). For smtp accounts, SERVER is `smtp` and LOGIN lists the addresses. |
| `account folders NAME` | Connect and show which folders will be archived, with their role (trash, junk, sent, …). |
| `account set-folders NAME` | Replace the folder filters with `--include` and `--exclude`. No flags: archive all folders. |
| `account set-schedule NAME --sync-interval V` | How often the web server syncs the account: `default` (`ARCHIVUM_SYNC_INTERVAL`), `manual` (not on the schedule; `sync` still syncs it) or a duration of whole minutes from `5m` to `720h`, such as `30m`. A new value below `ARCHIVUM_SYNC_INTERVAL_MIN` is refused. Prints the interval and the next sync. |
| `account rename NAME NEW-NAME` | Rename the account; its mail moves with it. |
| `account encrypt NAME on\|off [--yes]` | Switch the content encryption of the account's archived mail on or off: with it on, the subjects, addresses, bodies, attachment texts and envelopes of its messages are stored sealed in the database (the message files are protected by encryption at rest, which must be on: `on` refuses while it is off, also after `encryption disable`, and while an `encryption enable`, `disable` or `rekey` has not finished). `on` switches at once and the worker seals the existing messages in the background (`status` shows the progress and why it waits); the first switch on of the instance creates the content key and needs the archive key. An account that uses its group's message store first gets a store of its own (as `account separate`); messages from before message stores that it shares with other accounts wait for the [storage split](#storage-split). `off` prints the state and how many messages are sealed and changes nothing; `off --yes` switches off, and the worker decrypts them. `off` is refused, with and without `--yes`, while the customer group of the account's owner locks it (`group set-encryption NAME --lock off` unlocks). In the web UI, an account's owner switches it on (an admin, when it uses its group's message store) and only its owner switches it off, with the password; see [`PUT /api/accounts/{name}/encryption`](./api.md). A switch the same way says so and changes nothing. `on` prints the `warning:` line of `status` when PostgreSQL writes statements with their parameters to its log, as the background work sends the plaintext to the database as such parameters. Audited as `account.encryption`, the end of the background work as `account.encryption_done`. |
| `account set-password NAME` | Replace the stored password (`--password-stdin` to read it from stdin). |
| `account enable NAME`, `account disable NAME` | Include or exclude the account from automatic syncs. Archived mail is kept. A disabled smtp account answers `451`: the mail server keeps the copies queued for `maximal_queue_lifetime` (5 days by default) and then drops them. |
| `account remove NAME` | Remove the account. Archived mail is kept; see [Disabling and removing](../guide/accounts.md#disabling-and-removing). Refused while the account is being synced or imported into. Prints how to delete it completely with `account purge`. |
| `account purge NAME` | Delete a removed account completely: its locations, folders and the account; the name is free again. Messages also in another account stay there; messages whose last location is in this account are deleted like a retention deletion (record, attestation entry, file removed after `ARCHIVUM_RETENTION_FILE_GRACE`). Refused, naming the reason, for an account that is not removed, has a retention rule, is named by a legal hold (also a released one) or has mail covered by an active hold, is being synced, filled or imported into, or while another purge is open. Shows the locations to remove, the messages to delete and those kept (by owner and account), then asks for the number of messages to delete; `--count N` gives it instead and must match, `--dry-run` stops after the preview. Runs in batches (`--lock-timeout`, default 10 minutes, per batch); an interrupted purge resumes with the same command or when the web server starts. `--cancel` cancels an open purge: what it deleted stays deleted, the account stays removed. See [Deleting a removed account completely](../guide/accounts.md#deleting-a-removed-account-completely). |
| `account separate NAME` | As `user separate`, for one account. Says so when the account already has its own store. |
| `account access NAME` | List the [access by address](#access-by-address) of an smtp account: ID, user, address, first day, last day (`open` without one) and source. |
| `account access-remove ID` | Remove an entry of access by address; the user's next request no longer sees its mail. Audited as `account.access_remove` with `reason: operator`. |
| `account move NAME --to USER` | Hand the account and its archived mail to another user. Also for removed accounts; refused if the user already has an account with that name. A user of another customer group needs `--other-group`; the account's shares then end, and each is printed. That move is refused while the account uses its group's message store or shares a message row with another store; see [Deduplication](../guide/users.md#deduplication). The account leaves the old owner's [auditor grants](#auditors); a grant left without accounts is revoked; each is printed. Entries of [access by address](#access-by-address) that would cross groups end, and so does one the new owner holds as reader; each is printed. Warns when the account has a recurring fill: it goes on importing the same mailbox, now for the new owner. For an smtp account with usable [SMTP secrets or journal addresses](#smtp-secrets), prints that the old owner may know them and the command that rotates them. |

Account changes work while the account is being synced and apply from the
next sync; only `account remove` waits for the sync to finish. A command
that finds the account changed in the meantime (by the web UI or another
command) stops without changing anything; run it again.

Accounts belong to users, and names are unique per user. Every `account`
command takes `--user USER`; it is needed when several users have an account
with that name, and for `account add` when more than one user exists (with
exactly one user, new accounts are theirs; with none yet, the first user
created gets them). `account list` and `status` show all users' accounts
unless `--user` is given.

Folder filters: with `--include`, only those folders are archived; `--exclude`
then removes folders from what is left. Names are matched case-insensitively.

### Access by address

The owner of an smtp account lets users of their customer group read the
journal mail of given addresses, on the account's page or with the
[JSON API](./api.md#access-by-address); see
[Users](../guide/users.md#access-by-address). On the command line the
operator lists the entries with `account access NAME` and removes one with
`account access-remove ID`; no command gives or changes access.

```sh
./archivum account access journal --user anna
./archivum account access-remove 12
```

`user set-group` and `account move` print each entry they end
(`access by address ended: ID ADDRESS on OWNER/ACCOUNT for USER`).

### SMTP secrets

A mail server logs in to the SMTP server of an smtp account with the user
name `smtp-` and the account's ID, for example `smtp-42`, and a secret that
starts with `mas_`. The user name never changes. The secret is shown once;
the archive stores only its SHA-256 and its last 4 characters.

```sh
./archivum account smtp-secret journal               # the user name and the secrets
./archivum account smtp-secret journal --new         # a new secret, printed once
./archivum account smtp-secret journal --new --grace 0
./archivum account smtp-secret journal --new --journal-address   # a journal address, printed once
./archivum account smtp-secret journal --revoke 12
```

- Without a flag, the command prints the user name and lists the secrets
  and journal addresses: ID, kind (`login` or `journal`), last characters,
  created, expires, last used and state (`active`, `expiring`, `expired` or
  `revoked`). Revoked and expired ones stay listed for 30 days after their
  end.
- `--new` prints the user name, the secret and the line for the mail
  server's SASL password map. The current secret stays usable for
  `--grace` (whole days, default `7d`, at most `30d`), so the mail server
  can switch to the new one without losing mail. `--grace 0` revokes it at
  once. A secret that was already expiring is revoked: an account has at
  most two usable secrets.
- `--new --journal-address` creates a journal address instead and prints it
  once: the address Exchange Online delivers the account's journal reports
  to, without a login. Its local part, `journal-` and 52 characters, is the
  secret; the domain is `ARCHIVUM_SMTP_HOSTNAME`. While that is not set,
  or the SMTP server is off, the command prints the placeholder
  `<the SMTP server's host name>` instead, never the machine's own name; with
  the server on, a hint says to put the name in the SMTP server's certificate
  after the `@` and to set the variable. Only its SHA-256 and
  last 4 characters are stored. Journal addresses rotate like secrets,
  separately from them: `--grace` applies to the current journal address,
  and at most two are usable. A secret never works as a journal address, nor
  the reverse. Revoked and expired journal addresses are never usable again;
  the archive keeps them, unlisted after 30 days, until the account is
  purged. The command prints a hint when the SMTP server is off, runs with
  `ARCHIVUM_SMTP_AUTH=off`, or does not take Exchange Online's journal
  reports (`ARCHIVUM_SMTP_MICROSOFT_NETWORKS` is not set).
- `--revoke ID` revokes a secret or journal address at once: the SMTP server
  refuses a secret at the mail server's next message, also on a connection
  that is already logged in.
- Each change is recorded in the [audit log](../guide/audit-log.md)
  (`smtp_credential.create`, `smtp_credential.revoke`, with the `kind`),
  never with the secret or address.

The account's owner, who must be an admin, also manages the secrets and
journal addresses in the web UI, and every admin can list and revoke all of
them
([API](./api.md#smtp-secrets)). Locking the owner or moving the account to
another user does not stop the secrets or journal addresses: rotate them
with `--new --grace 0` (and `--new --journal-address --grace 0`) when
someone who knows one should no longer deliver mail.

### account fill

```sh
./archivum account fill journal --host imap.example.com --username alice@example.com --exclude Junk
./archivum account fill journal --host imap.example.com --username alice@example.com --exclude Junk \
  --keep-running --interval 12h
./archivum account fill journal                    # list the fills
./archivum account fill journal --interval 24h     # change the interval of the recurring fill
./archivum account fill journal --cancel           # stop the running or recurring fill
./archivum account fill journal --resume           # continue or resume it
```

| Flag | Default | |
|---|---|---|
| `--host HOST`, `--username USER` | | The IMAP server and login of a new fill. `--port` and `--tls tls\|starttls\|none` (default `tls`) as for `account add`, also for a server in your own network. |
| `--password-stdin` | asked for | Read the password from stdin. It is kept, encrypted with `ARCHIVUM_SECRET_KEY`, only while the fill runs; for a recurring fill as long as it keeps running, like the password of an IMAP account, and deleted when the fill is stopped. |
| `--include FOLDER`, `--exclude FOLDER` | all folders | Which folders to copy (repeatable; see [Folder filters](#accounts)). |
| `--confirm-folders` | off | Copy trash and spam folders too. |
| `--before DATE` | now | The cut-off of a one-time fill: RFC 3339, or `YYYY-MM-DD` for midnight UTC. A message is imported when its INTERNALDATE is before the cut-off plus one hour and the account did not receive the [same message](../guide/journaling.md#bring-in-the-mail-from-before-journaling) over SMTP (the same Message-ID, Date, From and Subject). Not with `--keep-running`. |
| `--keep-running` | off | A recurring fill: no cut-off, and after the first run here the web server runs it every `--interval`. On an existing fill, switches an ended fill on: the password is asked for again; the first run scans the fill's IMAP folders again from the start and imports what the cut-off left out, what the fill imported before is recognised without downloading it again. A fill from before `JOURNAL` first copies the messages of its own folders into `JOURNAL`, as locations, without storing any message file again; its old folders stay. |
| `--interval D` | `default` | How often a recurring fill runs: `default` (`ARCHIVUM_SYNC_INTERVAL`, 6 hours unless set) or a duration of whole minutes from `5m` to `720h`, not below `ARCHIVUM_SYNC_INTERVAL_MIN`. Alone, it changes the interval of a recurring fill. The next run is due that long after the last one started. With the schedule off (`ARCHIVUM_SYNC_INTERVAL=0`) there are no scheduled runs, and no fill is stale; a fill just started, switched on, resumed or interrupted still finishes its current run. The fills of all accounts share one queue in the web server, one at a time; a long one-time fill delays the recurring runs behind it. |
| `--cancel` | | Stop a running or recurring fill (after its current batch if it runs) and delete its password. What it imported stays. |
| `--resume` | | Continue a failed, partial, cancelled or interrupted fill, or make a stopped recurring one keep running again; asks for the password. A new password for a fill that fails at login works the same way: `--cancel`, then `--resume` with the new password. |
| `--fill ID` | see text | Which fill. Without it, `--cancel` and `--interval` take the only fill that runs or keeps running (and list the IDs if there are several), `--resume` and `--keep-running` the newest fill. |
| `--prefix` | | No longer accepted; fills started before still finish in their `PREFIX/<IMAP folder>` folders. |

Without flags it lists the fills, with the schedule, health and waiting
messages of recurring ones. The first run happens in the foreground and
prints the first message the account received over SMTP and then the
progress per folder; exit code `1` when some folders failed, `75` when the
account's group or the instance reached its
[storage limit](../guide/operations.md#storage-and-quotas): the fill then stays
running with what it stored, and the web server continues it once space is
freed. In the counts
per folder, `NEW` is the part of `IMPORTED` the account did not hold before
in any of its folders, even if the archive held the same bytes from another
account. The web UI
offers the same on the account's page; see
[Journaling](../guide/journaling.md#bring-in-the-mail-from-before-journaling)
and [Keep importing](../guide/journaling.md#keep-importing-recurring-fill). A
recurring fill behaves as follows.

**Which messages.** A recurring fill has no cut-off. A message is imported
when the account did not receive the same message over SMTP (the same
Message-ID, Date, From and Subject; see
[Journaling](../guide/journaling.md#bring-in-the-mail-from-before-journaling))
**and** its INTERNALDATE is at least **two hours** old. A younger message
waits for the next run: its journal copy may still be in the mail server's
queue. A message without a Message-ID, a Date or a From cannot be matched
with a journal copy; it is imported once it is two hours old (a duplicate
beats a gap). A date more than a day in
the future, from a server with a wrong clock, counts as old.

**After a restart.** The web server starts no run of a recurring fill in the
first 70 minutes after it started: while it was down, Postfix kept the
journal copies queued and retries them at least every 4000 seconds, and they
must arrive before the fill sees the mailbox copies. The account's page shows
such a run as waiting. Re-enabling a disabled smtp account starts no such
hold: the copies Postfix kept queued while the account answered `451` arrive
within about an hour, but an overdue recurring fill runs within a minute and
may import their mailbox copies first. To avoid that, stop the fill before
you enable the account and resume it an hour later.

**Incremental.** Each run continues every IMAP folder after the last UID the
previous run decided, like a sync. It stops at the first message that is
still waiting, so that one and everything after it are looked at again by
the next run: journaled ones cost only their header, imported ones are
recognised without downloading them. When a folder's `UIDVALIDITY` changes,
it is scanned again from the start.

**Moves and deletions are ignored.** A message moved from `INBOX` to
`Clients/Miller` keeps its Message-ID, INTERNALDATE and size; the fill knows
it imported it and does not download it again, and `JOURNAL` holds it once.
A message deleted in the mailbox stays in the archive; nothing is marked
*only in archive*, and no loss alert is sent. A folder deleted in the mailbox
is simply not visited; a renamed one is scanned like a new folder, without
downloading what the fill imported before.

**New folders** are picked up, subject to the fill's include and exclude
lists. A trash or spam folder that appears later is skipped, because nobody
confirmed it: the account's page lists it as such, and the command line shows
it as *not confirmed*. It is filled only if it was confirmed when the fill
started or was switched on, or if the fill's include list names it.

**Counts.** The account's page and the list show how often the fill runs,
when next, how the last run ended and its counts: imported and *waiting*
(younger than two hours). The counts are those of the last run, not of all
runs. Runs are not written to the [audit log](../guide/audit-log.md), like
scheduled syncs; starting, changing, stopping and resuming a fill are.

**Health and alerts.** A recurring fill that keeps failing, for example
because the mailbox's password changed, is noticed like a sync: after
`ARCHIVUM_ALERT_AFTER_FAILURES` failed runs in a row it is *failing*,
after two intervals without a successful run *stale*. The banner names the
account with the mailbox, such as "journal (alice@example.com)",
[`/healthz/sync`](../guide/operations.md#healthz-sync) lists the smtp account's
ID, and the [webhook alert](../guide/operations.md#webhook-alerts) names the
fill by its ID, and its mailbox with the detail `full`. Fills of a disabled account do not run, not even a run
that was about to start, and count as healthy; they run again once the
account is enabled.

**Moving the account** to another user (`account move`) keeps the fill
running: it goes on importing the same mailbox, now into the new owner's
account. The command warns about it; stop the fill if that is not wanted.

**Retention.** A journal copy that retention deleted no longer counts as
journaled. If the fill sees the mailbox copy of such a message again (after a
`UIDVALIDITY` change or a move into a new folder), it imports it once. Its
retention has usually ended too, so the next deletion run lists it.

## Archive

| Command | Purpose |
|---|---|
| `sync` | Copy new messages from all enabled accounts. Prints a line per account with `fetched=N new=N`; `new` counts the messages the account did not hold before in any of its folders, even if the archive held the same bytes from another account. Exits non-zero if any account failed. Accounts that are being synced elsewhere are skipped. An account whose customer group or the instance reached its [storage limit](../guide/operations.md#storage-and-quotas) is not synced, or its sync stops before the next message and keeps what it fetched: its line ends `paused:` with the limit, and without failures the command exits with `75`. With `ARCHIVUM_NOTIFY_WEBHOOK_URL` set, sends the alerts that became due at the end (for up to 15 seconds; failed deliveries are retried by the next sync or the web server). |
| `sync --account NAME` | Only these accounts (repeatable), also when disabled. `--user USER` limits to one user's accounts. |
| `sync --reconcile` | Also compare every selected folder with the server now, not only those due by `ARCHIVUM_RECONCILE_INTERVAL`. A plain `sync` reconciles due folders. The output adds `gone=N back=N flags=N` for accounts that were reconciled. See [Reconcile](../guide/syncing.md#reconcile). |
| `status` | Distinct messages per account with its ID, SOURCE, owner and the last sync result (`--user USER` for one user). SOURCE is `snapshot (IMAP)`, `complete (SMTP)` or `import`. Import accounts show `import` instead of enabled. `GONE` counts the account's messages that are no longer on its server (`-` for import and smtp accounts). For smtp accounts, LAST SYNC is when the account last received a message. `EVERY` is how often the web server's schedule syncs an IMAP account (`6h (default)`, `30m`, `15m (min)` when the floor raised it, `manual`, or `off` when the schedule is off), `NEXT SYNC` when it does next (`due` when that has passed, `-` when disabled or not scheduled), and `HEALTH` is `ok`, `failing` or `stale` as in `/healthz/sync`; this command cannot see the web server's queue, so an account waiting there may show `stale`. `FAILED` shows `-`, or how many syncs in a row failed and since when (`4x since 2026-10-01 12:00`). The ID is what [`/healthz/sync`](../guide/operations.md#healthz-sync) and alerts name. Without `--user`, a line shows the storage of the instance, exact: `storage: 1234 stored messages, 5.6 GiB; per group and account: ./archivum usage` (a message stored in several message stores counts once in each) ([`usage`](#usage) shows them per group and account). A line shows the newest [attestation](#attest), another the number of [retention rules and legal holds](#retention), `off` without a key, or `overdue` when it is older than twice `ARCHIVUM_ATTEST_INTERVAL`. Lines show the [storage split](#storage-split) (`storage split: 41 % (12,345 of 30,000 messages examined), 812 copies, 2.1 GiB written, started …`, and `done …` with the figures after a run, with the skipped and deferred messages), each separation that has not finished (`storage separation of account "info" from group "Default": … examined, … moved, … copied`), the customer groups that wait for their deduplication choice (`customer groups waiting for a deduplication choice: NAME, NAME (./archivum group set-deduplicate NAME on|off)`), and each [content encryption switch](#accounts) that has not finished (`content encryption of account "info" of "anna": encrypting, 1,200 of 30,000 messages converted, 40 moved from older stores, started …`), with why it waits, if it does: for the separation from the group's store, for the storage split, for messages with a missing or damaged file (`run verify`), or for a deletion run or a message job. While an account's content encryption is not off, a `warning:` line says when PostgreSQL writes statements with their parameters to its log (`log_statement`, `log_min_duration_statement`, `log_min_duration_sample` with a `log_statement_sample_rate` above 0, or a `log_transaction_sample_rate` above 0, with `log_parameter_max_length` not 0; or `log_parameter_max_length_on_error` not 0): the content of encrypted accounts can end up there in plaintext. The Compose file starts PostgreSQL with both set to 0. A line counts the [background jobs](../guide/operations.md#background-jobs) per kind: `jobs: attachment_text 12 queued (oldest 3m), 1 running, 2 failed`, also `retrying` for jobs that wait for another attempt, or `jobs: none`. A line shows encryption at rest: `on`, `off`, or an unfinished `encryption enable` or `disable` with its progress and the command that finishes it. Then a `schema:` line, and a `setup:` line: `complete since …`, waiting for the first admin from the [setup link](#setup-token) with the end of its window, its token expired, or no user yet; with `ARCHIVUM_ENCRYPTION_AT_SETUP=off` on an instance that is not set up, a second `setup:` line says that a new instance starts without encryption at rest. When the PDF reader could not be prepared in the process that ran them, a further line says `attachment text: PDF extractor unavailable for N message(s)`: the cause is in the log of the web server or worker; after fixing it and a restart, `jobs retry attachment_text`. Likewise `attachment text: OCR unavailable for N message(s); see the error in the log of serve or worker, restart it, then run ./archivum jobs retry attachment_ocr` when the OCR module could not be loaded. While scanned PDFs wait for [OCR](../guide/operations.md#background-jobs), a line counts the message copies: `attachment OCR: N message copies pending, recognised in the background`, or with `ARCHIVUM_OCR=off` (as this command reads it) `attachment OCR off: N message copies with attachments not recognised (ARCHIVUM_OCR=off)`. While older envelopes wait for their [address keys](../guide/operations.md#background-jobs), a line says `address keys: N envelopes left` (an estimate), or `address keys: envelopes not counted yet, filled in the background` before the first count; when sealed envelopes did not open, a further line says `address keys: N sealed envelope(s) did not open and have none; see ./archivum verify`, for a day after the job ends, while its row is kept. |
| `usage [--json] [--group NAME]` | Show the storage used, in message bytes: the instance, each customer group with its quota and state, and each account with its owner and group. See [usage](#usage). |
| `notify test` | Send a test message to `ARCHIVUM_NOTIFY_WEBHOOK_URL`. Prints the HTTP status (never the URL) and exits non-zero if the receiver did not accept it. See [Monitoring and alerts](../guide/operations.md#monitoring-and-alerts). |
| `notify mail-test --to ADDRESS` | Send one test mail to ADDRESS through the relay in `ARCHIVUM_MAIL_URL`, as [alert mail](../guide/email-alerts.md) goes (TLS required). Prints the relay and its reply code (`SMTP 250 2.0.0`), never the password or the reply's text, and exits non-zero if the relay did not take the mail. See [Email alerts](../guide/operations.md#email-alerts). |
| `import NAME --from PATH --format mbox\|maildir\|eml` | Import mbox files, a Maildir or a directory of `.eml` files into the import account `NAME`, created if needed, or with `--journal` into the folder `JOURNAL` of the existing smtp account `NAME`. See below. |
| `reindex` | Extract body text, To and Cc recipients, attachment names and the links between replies from messages archived by an older version, so search, its filters and conversations find them. Needed once after an upgrade that says so; see [Upgrades](../guide/operations.md#one-time-steps). Then it extracts the text of PDF, Office and text attachments of every message that has none yet (after the upgrade to 1.13.0, the Office files of older messages, without reading their PDFs again), and of every message that a customer group holds without being able to search its attachment text yet (see [Background jobs](../guide/operations.md#background-jobs)), in the foreground, newest first, until none is left, and prints `updated N message(s), extracted text of M attachment(s)`; `ARCHIVUM_JOB_WORKERS` (default 1; `0`, as set for a web server that leaves jobs to the worker, counts as 1 here) sets how many messages run at a time, PDFs one at a time. The web server or the worker does the same in the background; installations that run only `sync` or `import` from cron get attachment text only from `reindex`, so run it after them, for example in the same cron job. Messages that another process is extracting, or that wait for a retry, are left to it, and it says how many. It recognises no scanned PDFs: with `ARCHIVUM_OCR=on` it queues their OCR, which the web server or the worker runs. Safe to interrupt and rerun, and to run alongside the web server, the worker and syncs; a second `reindex` at the same time exits with `reindex already running`. |
| `verify` | Check the whole archive: the attestations, every message file is present and matches its hash, and no files lie around without a database row. See below. |
| `export --format mbox\|maildir --out DIR` | Write archived mail for a mail client, for `--user USER`, or `--account NAME` with an optional `--folder NAME`. See below. |
| `export --format gobd --out PATH` | Write a GoBD export of one customer group for a tax audit: the original messages, CSV tables, a checksum manifest and a signed statement, as a directory or a ZIP. See [export --format gobd](#export-format-gobd). |
| `export verify PATH` | Check a GoBD export (a directory or a ZIP) offline, without a database or configuration. See [export verify](#export-verify). |
| `backup DIR` | Dump the database into `DIR` with `pg_dump` (`<database>-<time>.dump`, named after the database: `mailarchive` in an installation from before 1.7, `keepia_archive` in one of 1.7 to 1.10, `archivum` in a new one with Docker Compose), next to `BACKUP-NOTE.txt`. With [encryption at rest](#encryption) on, the dump is encrypted while it is written (`<database>-<time>.dump.enc`, the plaintext only passes through a pipe), next to a copy of the keyring (`<database>-<time>.keyring`, wrapped under the archive keys); the note names the fingerprints of the keys that open it, never a key. With Docker Compose: `./archivum backup DIR`; without it, see [Backups without Docker](../guide/operations.md#backups-without-docker) for the connection `pg_dump` gets. See [Backups](../guide/operations.md#backups). |
| `restore-dump FILE [--keyring PATH] [--plaintext]` | Load a dump written by `backup` into a new, empty database, in one transaction (`pg_restore --no-owner --single-transaction --exit-on-error`); it refuses a database that holds anything, since `pg_restore --clean` cannot replace this schema (the partitions of the audit log); an encrypted dump is decrypted on its way, with the keyring copy next to it (or `--keyring`). A damaged or cut dump leaves the database as it was. Only an encrypted dump is authenticated: a dump without encryption is refused before anything is restored when the archive shows a sign of encryption at rest (an archive key is configured, the data directory has a keyring, the name ends in `.enc`, or a keyring copy lies next to it or `--keyring` is given), unless `--plaintext` is passed; check where such a dump came from first. `--plaintext` on an encrypted dump is refused. Without any of these signs, a dump without encryption is restored as it is. Then it reconciles the keyring and the state of encryption at rest with the data directory and prints what it changed: the newer of the dump's keyring and the keyring file wins and is written to the other (a recovery key added after the backup stays), the data keys of both are kept, copies of different archives are refused (before anything is restored when a keyring copy lies next to the dump, encrypted or not), and encrypted files next to a dump that says off make the state `encrypting`, finished by `encryption enable`. `--reconcile-only` does only the second step, for example after `migrate` on a dump older than the schema; `--plaintext` with it is refused. Refuses while a writer runs, and holds the writers lock and the migration lock until the reconciliation is done, also under `./archivum`, so that no writer starts during the restore and a starting `serve` or `worker` waits for it instead of migrating the empty database. With Docker Compose: `./archivum restore-dump [--plaintext] FILE`, which needs the image of the same release; without it, `pg_restore` gets the connection described in [Backups without Docker](../guide/operations.md#backups-without-docker). See [Restore](../guide/operations.md#restore). |
| `device-feed reset` | Make every device with an offline copy sync it again from the start, at its next check. Run it after the database was set back without `restore-dump`: a volume snapshot, a point-in-time recovery, or data replaced inside the same database. `restore-dump` does it itself, and `serve` at its start in another or a newly created database. Devices keep the files and texts that are still in the archive; no mail and no sign-in changes. See [Restore](../guide/operations.md#restore). |
| `audit --since DATE --format csv\|jsonl` | Write the [audit log](../guide/audit-log.md) of a period to stdout or `--out FILE`, oldest first. `DATE` is `YYYY-MM-DD`, a day in UTC, or RFC 3339 with an offset for another zone (`2026-10-01T00:00:00+02:00`). `--until DATE` (exclusive; a plain date includes the day), `--user NAME`, `--group NAME` (the entries of a [customer group](#groups)), `--group-id N` (by the group's id, also of a removed group) or `--without-group` (those without one: before 1.4.0, or instance-level), and `--action` with a group (`login`, `search`, `read`, `export`, `accounts`, `users`, `profile`, `api_keys`, `devices`, `sync`, `retention`, `auditor`) or an action, repeatable. See [Writing it out](../guide/audit-log.md#writing-it-out). |
| `attest` | Write a signed attestation over the archived messages now. See below. |
| `attest keygen [--rotate]` | Create the key that signs attestations, or replace it. See below. |
| `attest public-key` | Print the public key attestations are verified with. |
| `retention rule add\|list\|remove` | Retention rules: how long the mail of an account or folder must be kept. See below. |
| `hold add\|list\|release` | Legal holds: no deletion of what they cover. See below. |
| `retention preview\|show\|confirm\|cancel\|runs\|sweep` | Delete mail whose retention period has ended, in a reviewed run. See below. |
| `attest check [--file FILE] [--public-key FILE] [--offline]` | Check only the attestations, fast. See below. |
| `serve [--listen ADDR]` | Run the web server: UI, JSON API, sync schedule, attestations and, unless `ARCHIVUM_JOB_WORKERS=0`, the [background jobs](../guide/operations.md#background-jobs), with `ARCHIVUM_OCR=on` (the default) also the OCR of scanned PDFs, one at a time beside them. Default `127.0.0.1:8080`. Needs the secret key (`ARCHIVUM_SECRET_KEY_FILE` or `ARCHIVUM_SECRET_KEY`) and refuses to start without it with exit code `4`, before it listens. It listens at once; until it is ready, `/healthz` answers `503` with `{"status":"starting"}` and every other request `503` with `Retry-After: 5`. At start it waits for a running `migrate`, applies pending migrations with `ARCHIVUM_MIGRATE_ON_START=on`, and refuses with exit code `4` while migrations are pending or a newer version migrated the database; a failed migration ends it with exit code `3` ([Start-up migrations](../guide/operations.md#start-up-migrations)). Before it migrates, it refuses with exit code `4` an empty database while the data directory holds messages, as `migrate` does. Then it checks the secret key against the instance and refuses another one with exit code `4` ([`secret-key`](#secret-key)). |
| `worker` | Run only the background jobs, `ARCHIVUM_JOB_WORKERS` (1 to 8) at a time, and with `ARCHIVUM_OCR=on` (the default) one OCR of a scanned PDF beside them: no web server, SMTP, syncs, fills, attestations or retention. For a separate process with its own memory limit, with `ARCHIVUM_JOB_WORKERS=0` for `serve`; with Compose, the `worker` service. Stops on SIGTERM and hands running jobs back to the queue. Refuses `ARCHIVUM_JOB_WORKERS=0`. Starts like `serve`: start-up migrations, schema check, exit codes `3` and `4`; it does not listen and does not need or check the secret key (Compose gives it none). |
| `jobs retry KIND` | Queue the failed background jobs of `KIND` (for example `attachment_text`, or `attachment_ocr` for the OCR of scans) again, with their attempts reset, and print how many. `status` shows how many failed. Recorded in the audit log as `jobs.retry`. |
| <a id="storage-split"></a>`storage split` | Queue the storage split again, and the jobs of the separations that have not finished: each starts afresh at once from its first message, with its attempts reset, also one that waits for a retry or after a pause (a running job runs once more); a split that has not finished keeps the copies it counted. The split gives every message store that holds a message stored before the upgrade together with other stores a copy of its own; `serve` and `worker` queue it at start while such a message exists. Run it after restoring files the split or a separation skipped (`status` counts them, `verify` names them), or after a split or separation job failed. Recorded in the audit log as `jobs.retry`. See [Storage after the split](../guide/operations.md#storage-after-the-split). |

Commands that change users or accounts, `jobs retry`, `secret-key accept`, and `import`, `export`, `backup`
and `audit`, write an entry to the [audit log](../guide/audit-log.md) first;
if it cannot be written they do nothing. A GoBD export also records its end
(`data.export_done`). `sync`, `status`, `verify`, `export verify` and the
list commands are not recorded.

### import

```sh
./archivum import old-laptop --from /import/thunderbird --format mbox
./archivum import takeout --from "/import/All mail Including Spam and Trash.mbox" --format mbox --folder Gmail
./archivum import old-server --from /import/Maildir --format maildir --dry-run
./archivum import piler --from /import/piler-export --format eml --folder piler
./archivum import journal --journal --from /import/piler-alice --format eml --label piler
./archivum import journal --exchange-reports --from /import/alternate-mailbox.mbox --format mbox
```

| Flag | Default | |
|---|---|---|
| `--from PATH` | | A file or directory. With Docker Compose under `/import` (`./import` on the host, read-only). |
| `--format` | | `mbox`, `maildir` or `eml` (only files ending in `.eml`). |
| `--folder NAME` | from the files | The folder name of a single-folder source, or a prefix (`NAME/…`) for several folders. Required for `.eml` files directly in `--from`. Not with `--journal` or `--exchange-reports`. |
| `--user USER` | the only user | The owner of the account. |
| `--journal` | off | Import into the folder `JOURNAL` of the existing smtp account `NAME`, like a fill: no envelope, and messages the account received over SMTP are left out (counted as `JOURNALED`): the [same message](../guide/journaling.md#bring-in-the-mail-from-before-journaling), with the same Message-ID, Date, From and Subject. Source folders are merged. |
| `--label TEXT` | the `--from` path; a longer one needs `--label` | With `--journal`: the origin the message view shows ("Imported from files: TEXT"), 1 to 200 characters. |
| `--exchange-reports` | off | Import the Exchange Online journal reports of an export of a tenant's alternate journaling mailbox into the folder `JOURNAL` of the existing, enabled smtp account `NAME`: the original of each report sent to a journal address of `NAME` (in any state), with the envelope from the report, as a delivery would have stored it. Every other message is skipped and listed. Not with `--journal`, `--folder` or `--label`. See [Exchange Online reports from the alternate journaling mailbox](../guide/importing.md#exchange-online-reports-from-the-alternate-journaling-mailbox). |
| `--max-message-size SIZE` | `256MiB` | Larger messages are skipped; the import then exits `1` (`partial`). |
| `--dry-run` | off | List folders and message counts, store nothing. |

Running the same import again adds only what is missing. Progress goes to
stderr after every batch, a summary per folder to stdout. Exit codes: `0`
done, `1` messages skipped or an error, `75` paused at a
[storage limit](../guide/operations.md#storage-and-quotas): the import refuses
to start, or stops with "storage quota of group NAME reached after N
messages" and keeps what it read; run the same command again once space is
freed. Import accounts are never synced:
`sync --account NAME` refuses them, and `account enable`, `disable`,
`set-password`, `set-folders` and `folders` do not apply. `rename`, `move`
and `remove` work. Without `--journal` or `--exchange-reports`, an smtp
account is refused; with either, anything but an existing smtp account is,
and nothing is created; `--exchange-reports` also refuses a disabled one.
With `--exchange-reports` the summary counts `STORED` (a new location) and
`MERGED` (the original was there already, from a delivery or an earlier
run) per folder, and every skipped message follows on a line of its own
with its position in the source and its reason, a journal address only by
its hint (`…abcd`). See [Importing mail](../guide/importing.md),
[Into an smtp account](../guide/importing.md#into-an-smtp-account) and
[Exchange Online reports from the alternate journaling mailbox](../guide/importing.md#exchange-online-reports-from-the-alternate-journaling-mailbox).

### usage

```sh
./archivum usage
./archivum usage --group "Example Ltd" --json
```

Shows the storage used, in **message bytes**: the size of each unique
message, counted once however many folders and accounts hold it. Read-only,
not recorded in the audit log.

```
instance: 301234 messages, 21.4 GiB (exact), state ok
groups and accounts counted at 2026-11-13 09:00:12; groups include what was archived since

GROUP        MESSAGES  SIZE       QUOTA  STATE
Default      151020    10.7 GiB   -      ok
Example Ltd  10233     742.1 MiB  -      ok

ACCOUNT  KIND  OWNER  GROUP        MESSAGES  SIZE       EXCLUSIVE
anna     imap  anna   Default      52110     3.8 GiB    2.9 GiB
billing  smtp  bob    Example Ltd  8120      610.4 MiB  598.0 MiB
info     imap  bob    Example Ltd  2410      171.9 MiB  40.2 MiB
```

- **The first line** is the instance: exact at all times, and the same
  figure as the `storage:` line of [`status`](#archive).
- **Groups** count each message once per group: a message in two groups
  counts fully in each. `QUOTA` is the group's quota (`-` without one),
  `STATE` its quota state (see
  [Storage and quotas](../guide/operations.md#storage-and-quotas); set quotas
  with [`group set-quota`](#groups)). A row `Without group` appears while accounts
  without an owner exist, which happens only before the first user.
- **Accounts** show their messages and bytes, and in `EXCLUSIVE` the bytes
  no other account holds: what a [purge](#accounts) of the account
  would free. A removed account is marked `(removed)`.
- **When.** Groups and accounts are counted by a snapshot that a
  [background job](../guide/operations.md#background-jobs) of `serve` or
  `worker` takes every hour, and soon after a user or account moves to
  another group, a purge or deletion run ends, or an import or
  `restore-dump` ends. Between snapshots, a group's figure adds what was
  archived since, and deletions show at the next snapshot: it is an upper
  bound, with two exceptions until the next snapshot. Right after a user or
  account moves between groups, the groups show the moved bytes only from
  the snapshot the move requests (soon, while `serve` or `worker` runs).
  And a message whose only other copy in the group is deleted while it is
  being added is missing, one message per such race. Figures that no
  snapshot has counted
  yet show `-`; the second line then says `not counted yet`.
- A `warning:` line appears if the last snapshot found the instance
  counters off; the log of `serve` or `worker` names the figures.

| Flag | |
|---|---|
| `--group NAME` | Only this group and its accounts (case does not matter). |
| `--json` | The same as JSON: `messages`, `bytes`, `state`, `snapshotAt`, `counterDriftBytes`, `databaseBytes`, `relationBytes`, `groups` (`id`, `name`, `messages`, `bytes`, `quotaBytes`, `state`, `snapshotAt`), `withoutGroup` (only while it is shown) and `accounts` (`id`, `name`, `kind`, `removed`, `owner`, `group`, `messages`, `bytes`, `exclusiveBytes`, `snapshotAt`). |

Names are shown: this is the admin's shell on the host.

### verify

`verify` first checks the [attestations](#attest), then reads every
archived message from disk (decrypting an encrypted one) and hashes it
again, then checks every file in
the data directory's `messages/` and `tmp/` against the database. It
changes no database row and no archived file. Without an attestation key
and without attestations it prints `note: tamper evidence off` and works as
before.

| Finding | Meaning |
|---|---|
| `missing` | The database has the message, the file is gone. Listed with user, account, folder and UID. |
| `corrupt` | The file's content or size no longer matches its SHA-256, or an encrypted file fails authentication (modified, truncated, renamed from another message, or under a data key the keyring lacks). Listed like `missing`. |
| `bad-path` | The database points to a different path than the hash gives (`<sha256>.eml` and `<sha256>.enc` are both fine). |
| `plaintext` | With encryption at rest on: a message's file is still plaintext (`.eml`), also next to its encrypted file. During an unfinished `encryption enable` they are only counted. |
| `orphan` | A message file without a database row, for example after an interrupted sync or a restore from an older dump. |
| `stale-temp` | A file in `tmp/` left by an interrupted sync, untouched for an hour. Younger files may belong to a delivery in progress and are skipped. |
| `unexpected` | Anything else in `messages/` or `tmp/`: symlinks, other names. Never moved. |
| `io-error` | A file that could not be read. |
| `deleted` | The file of a message deleted by [retention](#deletion) or an [account purge](#accounts) that is not scheduled for removal. `--fix-orphans` schedules it for the next sweep instead of moving it aside. Files waiting out their grace period, also the old file of a message a [separation](#users) moved, are only a note. |
| `shared-row` | A message row that keeps the [message stores](../guide/operations.md#storage-after-the-split) from being apart: a location of another customer group on a store's row or a holding that does not match the locations (never legitimate), or rows the storage split or a separation left over while neither is queued or running, such as a row skipped because its file is missing or damaged: restore the file and run `./archivum storage split`. While they are queued or running, their open work is one note. |
| `plaintext-content` | A message row, attachment text or envelope stored in plaintext in the message store of an account whose [content encryption](#accounts) is `on`. Listed with the table, the message's hash and its store (the part of an attachment text, the location of an envelope), never with content. Also a user's tags and note in plaintext while the archive has a content key, listed with the user's ID and the message's hash; the next two kinds list them the same way. |
| `sealed-unreadable` | A sealed value that does not open under its content key and the message it belongs to (modified, moved to another row, or a record that does not decode), or any sealed value while the content keys are not open (without the archive key). Listed like `plaintext-content`. |
| `content-key` | A sealed value under a content key that is not live: retired, or never created. Listed like `plaintext-content`, with the key's number. |
| `removed` | An attested message is gone and no deletion was recorded. Listed with its hash and `attested by #N on DATE`. |
| `unattested` | A row inside an attested range that the attestation does not list (inserted afterwards). |
| `attestation` | An attestation no longer matches the database: another message at the same number, changed deletion records, or only the counts when its leaves file is gone. |
| `attest-file` | The attestation file differs from the database or does not parse, or a leaves file is missing or does not match its signed digest. |
| `chain` | A broken chain, a bad hash, a bad Ed25519 or ML-DSA-65 signature, or an untrusted key set: also an Ed25519-only attestation whose Ed25519 key belongs to a hybrid key set, a post-quantum attestation that names another ML-DSA-65 key than the one trusted with its Ed25519 key, and an Ed25519-only attestation after a post-quantum one. |
| `attest-stale` | A key exists and the newest attestation is older than twice `ARCHIVUM_ATTEST_INTERVAL`. |

Lines starting with `note:` are no findings: the attestation file lags
behind the database, deletions not yet signed, a key rotation, a message
archived again after a restore or kept by another message store
(`re-archived`, naming the row that holds it now),
`N messages wait for the storage split or a separation, which are queued or running`,
`attestations #1–#K-1 are covered by the post-quantum signatures of #K (hash chain)`,
and `the newest attestation #N has no post-quantum signature; run attest`
(the key set was rotated, no attestation written since). See [Tamper
evidence](../guide/tamper-evidence.md#findings).

| Flag | Default | |
|---|---|---|
| `--jobs N` | 4 | Files hashed in parallel, 1 to 16. |
| `--lock-timeout D` | `1m` | The orphan check waits this long while a sync writes files, then is skipped. |
| `--fix-orphans` | off | Move orphans and `stale-temp` files to `orphans/<UTC time>/` in the data directory. Delete that directory yourself once you are sure. |
| `--public-key FILE` | | Trust only the attestation key sets in this PEM file, for example an off-host copy of `signing.pub` (repeatable): each Ed25519 key, with the ML-DSA-65 key that follows it directly, if any. Files that pair one key differently are an error (exit 2). Default: `attest/signing.pub` and `attest/retired-keys.pem`. |

Exit codes: `0` nothing found, `1` findings, `2` the check is incomplete
(orphan check skipped, unreadable files, attestations but no trusted public
key, no database connection, wrong flags). Progress goes to stderr every 10,000 messages.

While the orphan check runs, it holds the blob lock, and syncs, fills,
imports and SMTP deliveries wait for it; the web UI keeps working. An SMTP
delivery that waits longer than 2 minutes gets `451`, and the mail server
retries it later.

### attest

An attestation records which messages the archive held, so that a message
removed afterwards can be noticed. Each one covers the messages archived
since the previous one, is chained to it by its hash and signed with the
key set: Ed25519 and ML-DSA-65 (post-quantum, format 2), or Ed25519 only
(format 1) with a key set from before 1.8.0 until it is rotated. It is stored in the database and appended to
`ARCHIVUM_DATA_DIR/attest/attestations.jsonl`, with a leaves file in
`attest/leaves/N.txt` that lists the SHA-256 of every message it covers. The
chain is tamper-evident, not tamper-proof: it does not stop anyone with
access to the database or the data directory from deleting mail.

```sh
./archivum attest keygen        # once: creates attest/signing.key and attest/signing.pub
./archivum attest               # write one now; the web server writes one every 24h
./archivum attest public-key    # print the public keys, for a copy off the host
```

`attest keygen` creates an Ed25519 and an ML-DSA-65 key, both in
`attest/signing.key` (mode 0600), and their public keys in
`attest/signing.pub`, the Ed25519 block followed by its ML-DSA-65 partner.
It prints both public keys and refuses if a key exists. Copy the whole
`attest/signing.pub` off the host (password manager, printout, your auditor).
`attest keygen --rotate` moves the current key set, Ed25519-only or hybrid,
to `attest/retired-keys.pem`, where it stays trusted for older attestations,
and creates a new hybrid key set; it prints the retired set. Use it when a
key was lost or may be known to others, and once to upgrade an Ed25519-only
key set from before 1.8.0; then run `attest` at once, so that the first
post-quantum attestation covers the chain, and copy the new `signing.pub`
off the host. The web server needs no restart: it reads the key file for each
attestation, and `attest` refuses a key set other than the one in
`signing.pub`, and an Ed25519-only key after a post-quantum attestation. `attest public-key` prints the PEM blocks and both raw keys,
or notes `Ed25519 only` for an old key set, as `status` and the web server's
log do. See [Post-quantum
signatures](../guide/tamper-evidence.md#post-quantum-signatures).

The web server writes an attestation every `ARCHIVUM_ATTEST_INTERVAL`
(default 24h), also when nothing changed: the daily entry shows that the
archive was checked that day. Without a key, attestations are off; the web
server still starts and logs `attestations off`.

The database and the file must agree. Entries that only the database has
(after a crash between the two writes) are copied to the file by the next
run. Entries that only the file has (a database restored from a backup older
than the file) are checked and imported, and messages archived since the
restore inside an imported range get new numbers; the web server does this
at its start too. See [Restore](../guide/tamper-evidence.md#restore-from-a-backup).
If they disagree in any other way, for example a changed line, `attest`
writes nothing and fails.

`attest check` runs only the attestation part of `verify`, without reading
message files:

| Flag | |
|---|---|
| `--public-key FILE` | Trust only the key sets in this PEM file (repeatable), such as the copy of `signing.pub` kept off the host. Pass the retired keys too after a rotation. Files that pair one key differently are an error (exit 2). |
| `--file FILE` | Compare another copy of `attestations.jsonl`, such as the off-host one, with the database. It must be a prefix of the database chain. Its leaves are read from `attest/leaves/`. |
| `--offline` | No database: check `--file` (default `attest/attestations.jsonl`) alone: chain, signatures, totals, and every leaves file in the `leaves/` directory next to it. Without `--public-key`, `signing.pub` and `retired-keys.pem` next to the file are trusted. |

Exit codes as for `verify`. See [Tamper evidence](../guide/tamper-evidence.md).

### retention

A retention rule keeps the mail of an account, or of one folder of it, for a
number of years after the end of the year it was received or sent in. The
date is the later of the Date header and the received date, but never later
than when the archive stored the message, so an mbox from 2015 imported in
2026 counts from 2015. Without a rule, mail is kept for ever. When several
rules match a message, the longest wins, also across other users' accounts
that hold the same message. **Rules alone delete nothing**; deletion is a
separate, reviewed step, see [Deletion](#deletion). The background, GoBD and
a template for the procedure documentation are in
[Retention and legal hold](../guide/retention.md).

```sh
./archivum retention rule add --account work --years 8 --note "§147 AO, invoices by mail"
./archivum retention rule add --account work --folder Newsletter --years 1 --force
./archivum retention rule list
./archivum retention rule remove 2
```

| Flag of `rule add` | Default | |
|---|---|---|
| `--account NAME` | | The account; `--user` when several users have one with that name. Removed accounts work too. |
| `--folder NAME` | all folders | One folder, matched exactly. An account has one rule for all folders and at most one per folder. |
| `--years N` | | 1 to 100. Under 6 (business letters, §147 AO) only with `--force`. |
| `--time-zone TZ` | `Europe/Berlin` | Where the year ends. |
| `--note TEXT` | | For example the legal basis. |

Rules are not changed: remove one and add another. Which period applies is a
legal question (GoBD: 6 years for business letters, 8 for accounting
vouchers such as invoices, 10 for books); check with your tax adviser. The
message view in the web UI shows when a message's period ends. `status`
shows the number of rules and active holds.

### hold

A legal hold stops the deletion of the mail it covers while it is active,
whatever the rules say: during a tax audit, a lawsuit or an investigation.

```sh
./archivum hold add "Tax audit 2026" --reason "Betriebsprüfung, letter of 2026-09-01" --account work --until 2024-01-01
./archivum hold add "Falcon dispute" --reason "lawsuit 12 O 345/26" --account work --since 2024-01-01 --until 2025-12-31 --query falcon
./archivum hold add "Meier audit" --reason "Betriebsprüfung Meier GmbH" --group "Steuerbüro Meier"
./archivum hold list [--released]
./archivum hold release 1 --note "audit closed on 2026-12-01"
```

Every condition given must match: `--user`, `--account`, `--group` (the
accounts of a [customer group](#groups)'s users, also of users who join it
later; a `--user` or `--account` must be in it), `--since` and
`--until` (the Date header or received date; mail without a readable Date
header counts as inside, and one day is added at each end). A search filter
(`--query`, `--sender`, `--recipient`, `--attachment`, `--has-attachment`) can
be added. A filter is matched by search, as the mail's owner sees it, when the hold is added and again before every
deletion; matches are only ever added. The filter does not limit what the hold
keeps: no mail of its user, account, group and period is deleted, whatever the
filter finds. It never searches SMTP envelopes:
`--recipient` matches the To and Cc headers only, not envelope (BCC)
recipients; hold the smtp account to keep journal mail by its envelope. Without
user, account, group and period the hold keeps the whole archive, also with a
filter. Without a filter that needs `--all`.

Holds are released with a note, never deleted. A user named by a hold can
therefore not be removed (lock them instead), an account whose owner is on
hold cannot be moved to another user, and an empty account named by a hold
is kept as removed instead of being deleted. A user cannot leave a group
whose active hold covers their accounts (`user set-group`), an account
cannot move into another group while such a hold covers it, and a group that
a hold names stays (`group remove` is refused). `hold list` shows a group
hold as `group NAME`, and every hold's number of matched messages; the web
interface shows that number only for an admin's own holds.

`hold list` also prints who added each hold, in `CREATED BY`: the web user
who did, by their name; for a web user removed since, the name from the
hold's `hold.add` audit entry, marked `(removed)`; `cli` for the command
line; and `unknown` without either — the entry's audit partition is gone,
or the row was written by hand.

### deletion

Deletion is a reviewed run, never a silent job:

```sh
./archivum retention preview          # create run 3: what may be deleted now, by account, folder and year
./archivum retention show 3           # every message: date, sender, subject, places, end of its period
./archivum retention show 3 --format csv > run-3.csv
./archivum retention confirm 3        # asks for the number of messages, then deletes
./archivum retention cancel 3         # or drop the run; nothing is deleted
./archivum retention runs             # past runs and their counts
```

A message is a candidate only if **every** location of it, in every user's
accounts, has a retention rule whose period has ended and no active legal
hold. A location without a rule keeps the message for ever. Only one run can
be open at a time. To drop the locations of a removed account without rules,
use [`account purge`](#accounts).

`confirm` deletes in batches of 500. Each batch waits for the blob lock
(`--lock-timeout`, default 10 minutes, while syncs and imports write files)
and checks every candidate again: a rule removed, a legal hold added or a new
location since the preview keeps it (`kept`). For every deleted message it
writes a record (hash, size, dates, number of locations; no subject, sender
or recipients) and a deletion entry that the next
[attestation](#attest) signs, and deletes its locations and row. An
interrupted run resumes with `confirm` again, or when the web server starts.

The message files stay for `ARCHIVUM_RETENTION_FILE_GRACE` (default 7
days), so a backup made meanwhile has every file its dump needs and
restoring the last dump undoes a wrong deletion. The web server removes due
files every hour; `retention sweep` does it by hand. A file whose message
was archived again stays.

A deleted message is not archived again where it would already be expired,
in the accounts and customer groups it was deleted from: a sync after a
`UIDVALIDITY` change, a copy in another selected folder, an import or an
SMTP delivery skips it (`sync` prints `deleted=N`, `import` a line, and SMTP
answers 250), as long as no account of that group holds it. A message
deleted by a run counts as deleted from every account and group that held
it; one removed by an [`account purge`](#accounts), also one that stays in
other accounts, from that account and its group (accounts without an owner
form one group). In other groups, once the group holds it again, and in an
account without a rule or with a longer one, it is archived again, as if
that location had existed at deletion. Messages deleted by a version before
1.6.0 count as deleted in every group that holds no copy.

After restoring a dump older than a run, its messages come back as rows;
once their files are removed, `verify` reports them as `missing` and
`export` skips them as "deleted by retention". Run `retention preview`
again.

### export

```sh
./archivum export --user anna --format mbox --out /data/export/anna
./archivum export --account private --folder INBOX --format maildir --out /data/export/inbox
```

Writes one mbox file (`DIR/<account>/<folder>.mbox`, mboxrd) or one Maildir
(`DIR/<account>/<folder>/{cur,new,tmp}`) per folder. Each message is written
once per folder, byte for byte; the mbox adds a final newline where one is
missing. Removed accounts are included, mail synced during the export is not.
`DIR` must not exist; it appears when the export is complete. Characters that
cannot be part of a file name (`/`, `\`, `%`, control characters, a leading
`.`) are written as `%XX`.

One export never mixes users: give `--user`, or `--account` (with `--user`
when several users have an account with that name). With Docker Compose,
`DIR` must be under `/data`, which is `./data` on the host. The export is
not encrypted: while encryption at rest is on, an export inside the data
directory gets a warning on stderr; delete it once it is used. Exits `1` if
messages were skipped because their file is missing or corrupt (run `verify`).
See [Exporting mail](../guide/operations.md#exporting-mail).

<a id="export-format-gobd"></a>

### export --format gobd

```sh
./archivum export --format gobd --group "Meier GmbH" --out /export/meier-2025 \
  --since 2025-01-01 --until 2025-12-31 --requested-by "Steuerberater Huber, Ticket 4711"
./archivum export --format gobd --user anna --user ben --group "Meier GmbH" --out /export/meier-anna-ben.zip
./archivum export --format gobd --hold 3 --group "Meier GmbH" --out /export/hold-3
./archivum export --format gobd --grant 12 --group "Meier GmbH" --out /export/meier-grant-12
```

Writes a GoBD export ([format v1](../development/architecture.md#gobd-export-format-v1))
of one customer group for a tax audit ("Datenüberlassung"): every selected
message's original `.eml`, `messages.csv`, `locations.csv`, `missing.csv` and
`index.xml`, `SHA256SUMS` and the signed `STATEMENT.txt`. A path ending in
`.zip` gives a ZIP of the same files (at most 200,000 messages: `use a
directory or split by year`), any other path a directory. Check it with
[export verify](#export-verify). See [GoBD export](../guide/gobd-export.md) for
the customer's side and [Operations](../guide/operations.md#gobd-export) for the
operator's.

What it covers, combined with `--since DATE` and `--until DATE` (the date of
the message; a plain date is a day in `--time-zone`, default
`Europe/Berlin`, and `--until` includes that day):

- `--user USER` (repeatable): every account of these users, removed ones
  included; `--account [OWNER/]NAME` (repeatable): these accounts, `NAME`
  alone for a name only one account has (also one without an owner);
  `--folder NAME` (repeatable) only with exactly one `--account`. The two
  combine.
- `--hold ID`: the places a legal hold covers. For a hold with a search
  filter, these are the places search found. The hold can keep more, also
  without a filter: mail it keeps only because of the day added at each end of
  its period, or because its `Date` is not readable, is not exported. The hold
  must name a user, an account or a customer group; a hold over every customer is refused
  (`name the users with --user`).
- `--grant ID` (see `auditor list`): exactly the accounts, folders and
  message period of an [auditor grant](#auditors); the owner's other
  accounts and folders and mail outside the period are left out. Also a
  grant that has not started or has ended; a revoked grant, also one a
  group move revoked, is refused with exit code 2 (`auditor grant 12 was
  revoked`). The grant's owner is the export's one owner, so it is in the
  owner's customer group.
- `--group NAME` alone: every user of the group as the export's snapshot
  sees them, with all their accounts.

One export covers **one customer group**. A selection whose users and
accounts are not all in one group, or all without a group (accounts without
an owner), is refused with exit code 2 and names each and its group:
`the selection spans customer groups: anna (Meier GmbH), kim (Schulz KG);
one export covers one customer group`. Nothing is left out silently. With
two or more groups, `--group NAME` or `--without-group` is required and
checked (`the selection is in Schulz KG, not Meier GmbH`); with one group
both are optional. `--without-group` alone is refused (`name the accounts
with --account`).

Everything is read in one database snapshot, which holds no locks: users,
the Users page and group moves are not delayed. A user or account that
changes group after the snapshot is named on stderr, the export stays
complete as of the snapshot, and the command exits 3. A rename of the group
does not count; the statement keeps the name the snapshot saw.

With an attestation key, an attestation is written first if messages came
since the newest one (it waits for one being written), and `STATEMENT.txt`
is signed; `--no-attest` skips the attestation. Without a key the statement
is unsigned (`sig none`) and the export still runs. `attest/` holds the
newest attestation only; `--with-chain` adds the whole chain,
`--with-leaves` the leaves files of the attestations the messages name
(both hold hashes and counts of other customers' mail).

A directory is written into `PATH.partial` (directories 0700, files 0600,
each file under a temporary name until it is complete), synced to disk and
renamed to `PATH` at the end. If the export is interrupted, run the same
command with `--resume`: it keeps the files that are already right, writes
the others and removes those no longer selected, with the same selection
and cutoff; it is refused (exit 2, `the selection's group changed since the
export started; start a new export`) when a selected user or account
changed group meanwhile. Without `--resume`, an existing `PATH.partial` is
refused. Before writing, it checks that the selection fits into the free
space (plus 2 %). A ZIP is not resumed; an interrupted one is removed.

`--requested-by TEXT` records who asked for the export. Both audit entries,
`data.export` (before anything is read) and `data.export_done` (with the
counts and the SHA-256 of `SHA256SUMS` and of `STATEMENT.txt`), are
recorded under the export's customer group; see
[the audit log](../guide/audit-log.md#what-is-recorded). With `--grant`, both
are targeted at the grant's owner and carry `auditor_grant` and the owner in
`via_owners`, so the export is in the owner's Log (as the operator's) and in
the admin's view of the grant.

The export is not encrypted. With Docker Compose, write it to `/export`,
which is `EXPORT_DIR` on the host (default `./export`), outside the data
directory; with encryption at rest on, an output inside the data directory
gets a warning. With encryption at rest on, the export needs the archive
key, like `export` to mbox or Maildir, and refuses without it before the
audit entry; it reads the messages decrypted, so its files are the same as
those of the same archive in plaintext. Exit codes: `0` complete, `1` messages missing (listed on
stderr and in `missing.csv`) or an error, `2` a usage error or a refused
selection, `3` complete, but a selected user or account changed group after
the snapshot.

### export verify

```sh
archivum export verify ./export-2026-11 --public-key signing.pub
archivum export verify export.zip --public-key signing.pub \
  --attestations attestations.jsonl --expect-group "Meier GmbH"
```

Checks a GoBD export ([format v1](../development/architecture.md#gobd-export-format-v1)),
a directory or a ZIP, offline: it needs no database, configuration or key, so
the customer or an auditor can run it on their own computer. It reports every
finding, one per line, then the export's customer group and owners and a
summary:

- `manifest`: `SHA256SUMS` is missing or malformed, lists a path twice or one
  outside the format, or is not the file whose digest `STATEMENT.txt` names.
- `changed`: a file's bytes differ from `SHA256SUMS`, or a message file's from
  its name (its SHA-256) or its size in `messages.csv`.
- `missing-file`, `extra-file`: a file that `SHA256SUMS` or a table names is
  not there; a file of the format that `SHA256SUMS` does not list.
- `name`: an entry an export cannot have: a name outside the format, a
  duplicate (also one that differs only in case or Unicode normalization),
  `..`, an absolute path, a backslash, a directory or symbolic link entry, an
  entry larger than the tables say, an entry with execute or other special
  permissions, or a ZIP that is not readable, larger in entries than an export
  can be, or not exactly as archivum writes it (a comment, extra fields, data
  before, between or after its parts). A ZIP packed again by another program
  is refused too: unpack it and check the directory.
- `index`: a table that is not in the format (header, quoting, an unneutralized
  formula, a date), or tables that disagree with each other or with the counts
  in the statement; `index.xml` that does not describe the tables.
- `statement`: `STATEMENT.txt` is missing, not in the format, badly signed
  (format 2: either signature), or signed with a key set that `--public-key`
  does not trust; unsigned with `--public-key`; signed with Ed25519 only
  (format 1) under the Ed25519 key of a hybrid key set, or while naming a
  post-quantum (format 2) attestation. A format 1 statement verified
  against a hybrid key set gets the note `the statement is signed with
  Ed25519 only`.
- `chain`: the attestation in `attest/` does not match the statement, is not
  in `--attestations` (with a full chain: not a prefix of it), or a message is
  not in the leaves file of its attestation.
- `incomplete`: the statement says `complete no`; `missing.csv` lists messages
  without a valid file.
- `owner`: a row of `locations.csv` names an owner that is not in the
  statement's `owners`.
- `group`: with `--expect-group NAME`, the statement names another customer
  group (case is ignored; `none` for an export without a group).

`--public-key FILE` (repeatable) trusts only the keys in the given PEM files.
Pass the copy of `signing.pub` kept off the archive's host, never
`attest/signing.pub` from the export itself: whoever changed the export could
have replaced that file too. Without the option the keys in the export's
`attest/` directory are trusted, which shows only that the export is
consistent; a note says so. Names from the export are printed quoted when
they contain control characters. `--attestations FILE` compares the
attestation with the off-host copy of `attestations.jsonl`; leaves files in a
`leaves/` directory next to it are used to check every exported message when
the export has none. Exit codes: `0` nothing found, `1` findings, `2` the
export cannot be opened or a usage error. Without the tool,
`sha256sum -c SHA256SUMS` in the export checks the files, not the signature.

