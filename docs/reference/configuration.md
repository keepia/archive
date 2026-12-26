# Configuration

This page is for the operator. All settings are environment variables; with
Docker Compose they come from the instance's `.env` (see `.env.example`), which
only the operator edits. Users change nothing here. The settings they notice
are named on the guide pages: the default sync interval
(`ARCHIVUM_SYNC_INTERVAL`), the 2FA requirement
(`ARCHIVUM_REQUIRE_2FA`), the instance's address for passkeys
(`ARCHIVUM_PUBLIC_URL`) and the SMTP server for
[journaling](../guide/journaling.md).

## Old variable names

Every variable has up to two old names, with the same rest of the name:
from 1.7 to 1.10 they started with `KEEPIA_ARCHIVE_`, until 1.6 with
`MAIL_ARCHIVE_`
(`KEEPIA_ARCHIVE_SECRET_KEY` and `MAIL_ARCHIVE_SECRET_KEY` are
`ARCHIVUM_SECRET_KEY`). Every old name still works, for each variable on
this page and for `ARCHIVUM_COMMAND`, `ARCHIVUM_OPERATOR` and
`ARCHIVUM_KEYRING_COPY`, which `./archivum` sets; they will be removed in a
later major release. The variables that came in 1.7 to 1.10 (the
`ARCHIVUM_OAUTH_*` names and `ARCHIVUM_SMTP_MICROSOFT_NETWORKS`) have only
the `KEEPIA_ARCHIVE_` name as their old one. See
[Renamed variables](../guide/operations.md#renamed-variables-1-7-0).

- An empty value counts as not set, under any name.
- The newest name wins: `ARCHIVUM_`, then `KEEPIA_ARCHIVE_`, then
  `MAIL_ARCHIVE_`; an older name is read only when no newer one is set.
- Several names set to the same value: the value is used, with the warning
  below.
- Two names set to different values: every command, `serve` and `worker`
  included, refuses to start with exit code `4`, before it does anything.
  The message names the name in effect and the other one and says to
  remove the other one, never a value.
- A variable and its file (`ARCHIVUM_SECRET_KEY` and
  `ARCHIVUM_SECRET_KEY_FILE`, the archive key and the setup token
  likewise): each is resolved on its own first, so an old name of one with
  the new name of the other counts as both set and is refused.
- While an old name is set, each process logs one warning at start on
  stderr (level `WARN`, silent at `ARCHIVUM_LOG_LEVEL=error`), naming
  the old variables and their new names.
- With Docker Compose, the bundled `docker-compose.yml` passes each variable
  of `.env` under its new name, falling back to the old ones (newest
  first), and under each old name as it is, so that the app can warn.
  `ARCHIVUM_IMAGE`, `ARCHIVUM_VERSION`, `ARCHIVUM_DB_NAME` and
  `ARCHIVUM_PGDATA_VOLUME` fall back to their `KEEPIA_ARCHIVE_` names, and
  the image and the version also to their `MAIL_ARCHIVE_` names, in
  Compose and `./archivum`.
- A child process (`pg_dump`, `pg_restore`, the write check of the data
  directory) never gets a variable under any of the three names.

## archivum

| Variable | Default | Description |
|---|---|---|
| `ARCHIVUM_DATABASE_URL` | (required) | PostgreSQL connection URL. Compose sets it from `POSTGRES_PASSWORD`. |
| `ARCHIVUM_SECRET_KEY` | (required by `serve`, and to add accounts and sync) | 32 bytes, base64. Encrypts IMAP passwords and TOTP secrets. Create with `openssl rand -base64 32` or `./archivum keygen`. The web server refuses to start without it, and with another key than the instance's: see [The secret key](./security.md#the-secret-key) and [`secret-key accept`](./cli.md#secret-key). The worker does not need it. |
| `ARCHIVUM_SECRET_KEY_FILE` | (none) | File holding the secret key, base64 (Compose: `/secret-key/secret.key`, from `SECRET_KEY_DIR`). Preferred; a systemd credential or a Docker secret works too if group and others have no permission on it. Setting both this and `ARCHIVUM_SECRET_KEY` is refused. Refused when group or others have any permission on it (0400 or 0600 are fine; 0440 or 0644 are not), when it is not a regular file and when it lies inside the data directory. The error names the reason, never the key. Every refusal of the secret key ends a command with exit code 4. |
| `ARCHIVUM_DATA_DIR` | `./data` (`/data` in Docker) | Directory for the message files (`.eml`, or `.enc` with encryption at rest) and the keyring. |
| `ARCHIVUM_SYNC_INTERVAL` | `6h` | How often the web server syncs each enabled account without its own interval, and runs each [recurring fill](../guide/journaling.md#keep-importing-recurring-fill) without its own. A Go duration like `30m` or `12h`; at least `5m` and at least `ARCHIVUM_SYNC_INTERVAL_MIN`; `0` turns the schedule off for every account and every recurring fill (a fill just switched on, resumed or interrupted still finishes its current run). See [The schedule](../guide/syncing.md#the-schedule). |
| `ARCHIVUM_SYNC_INTERVAL_MIN` | `5m` | The shortest interval the schedule syncs any account at, or runs a recurring fill at, also one with a shorter own interval. From `5m` to `720h`. |
| `ARCHIVUM_RECONCILE_INTERVAL` | `24h` | How often a sync compares each folder with the server, to mark messages deleted there and update flags. Used by the web server's schedule and by `sync`. At least `1h`; `0` reconciles only with the **Check server** button or `sync --reconcile`. See [Reconcile](../guide/syncing.md#reconcile). |
| `ARCHIVUM_ALLOWED_HOSTS` | `localhost,127.0.0.1,::1` | Host names the web server accepts in the `Host` header, comma-separated. See [Security](./security.md#dns-rebinding). Over plain HTTP under a host name other than `localhost` or a loopback address the guard against requests from HTML mail does not work; the server then logs a warning once per such name (see [Plain LAN access](./security.md#plain-lan-access)). |
| `ARCHIVUM_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `ARCHIVUM_MIGRATE_ON_START` | `off` (Compose: `on`) | `on`: `serve` and `worker` apply pending database migrations when they start, as `migrate` does, under the same lock. `off`: they refuse to start (exit code 4) while migrations are pending. Either way they wait while a `migrate` or another start migrates, and refuse a database that a newer version migrated. See [Start-up migrations](../guide/operations.md#start-up-migrations). |
| `ARCHIVUM_SETUP_TOKEN_FILE` | (none) | File holding the setup token of a new instance (Compose: `/secret-key/setup.token`, from `SECRET_KEY_DIR`); read by `serve` only. While no user exists, the link `ARCHIVUM_PUBLIC_URL/#setup=<token>` creates the first admin, once, within 7 days of the first start with this token; another token starts a new window, a start without one revokes it, and after the first user it is not used. 32 to 256 printable ASCII characters without spaces, not one of the instance's keys; [`setup token`](./cli.md#setup-token) prints one. Preferred over `ARCHIVUM_SETUP_TOKEN`; both set is refused. The file has the rules of the secret key file. Every refusal ends `serve` with exit code 4 and names the reason, never the token. See [Start from configuration](../guide/getting-started.md#start-from-configuration). |
| `ARCHIVUM_SETUP_TOKEN` | (none) | The setup token itself, for a secret manager that sets variables. |
| `ARCHIVUM_REQUIRE_2FA` | `false` | `true` or `false` (also `on`/`off`, `1`/`0`, `yes`/`no`); another value stops the start. Require TOTP for all non-admin users. Administrators always require TOTP. |
| `ARCHIVUM_PUBLIC_URL` | (none; Compose: `http://localhost:WEB_PORT`) | The address you open in the browser, like `https://archive.example.ts.net`: scheme, host name and port, no path. Passkeys work only there; without it they are off. Only `https://` with a host name, or `http://localhost`. Its host is accepted in addition to `ARCHIVUM_ALLOWED_HOSTS`. Changing the host later makes existing passkeys unusable. |
| `ARCHIVUM_ALERT_AFTER_FAILURES` | `3` | How many syncs of an account (or runs of a recurring fill) in a row must fail before it counts as failing: the alert, the banner and [`/healthz/sync`](../guide/operations.md#monitoring-and-alerts) use it. `1` to `100`. |
| `ARCHIVUM_FILL_MAX_FOLDER_MESSAGES` | `500000` | How many messages a [fill](../guide/journaling.md) lists of one IMAP folder per pass; its Message-IDs may take 96 bytes per message of this limit in all. A larger folder fails with an error that names this setting. `10000` to `10000000`; each 100,000 more cost about 42 MiB of the web server's memory. See [IMAP limits](../guide/operations.md#imap-limits). |
| `ARCHIVUM_RECONCILE_MAX_MESSAGES` | `2000000` | Folders with more messages are not [reconciled](../guide/syncing.md#reconcile); their sync ends `partial` with an error that names this setting. `10000` to `20000000`; each 100,000 more cost about 9 MiB. |
| `ARCHIVUM_IMAP_MAX_FOLDERS` | `10000` | How many folders one IMAP account may list. More fail the whole sync, fill or login check, with an error that names this setting. `100` to `200000`; each 1,000 more cost up to about 13 MiB. A login check may read about 1.1 KiB per folder of this limit, at least 16 MiB. |
| `ARCHIVUM_IMAP_IDLE_TIMEOUT` | `2m` | How long an IMAP server may send nothing while a command is in flight before the connection is closed (the folder fails; the next one gets a new connection). From `30s` to `30m`. |
| `ARCHIVUM_IMAP_ALLOWED_NETWORKS` | (none) | Internal networks and addresses the archive may connect to for IMAP, in addition to all public ones, comma-separated: `192.168.1.20, fd00:1234::/64`. No host names. Without it, accounts and fills on a server with an internal address fail with an error that names the address. See [Login checks](./security.md#login-checks). |
| `ARCHIVUM_STORAGE_QUOTA` | (none) | The instance's storage quota in message bytes after deduplication (each unique message once), like `500GiB` or `2TiB` (KiB, MiB, GiB, TiB: powers of 1024; KB, MB, GB, TB: powers of 1000); empty or `0`: none. It is the upper bound of every [group quota](./cli.md#groups). See [Storage and quotas](../guide/operations.md#storage-and-quotas). |
| `ARCHIVUM_STORAGE_WARN_PERCENT` | `80` | From this share of a quota (the instance's and every group's) its scope is in `warn`. `1` to `99`. |
| `ARCHIVUM_STORAGE_SMTP_OVERFLOW_PERCENT` | `10` | At 100 % of a quota syncs, fills and imports pause; the SMTP server still accepts journal mail up to 100 % plus this share, then defers it with `452 4.3.1`. `0` to `100`. |
| `ARCHIVUM_MIN_FREE_DISK` | `1GiB` | While the file system of `ARCHIVUM_DATA_DIR` has less free space, nothing new is stored (`disk_low`: syncs, fills and imports pause, SMTP defers), also without a quota. `0` turns it off. |
| `ARCHIVUM_NOTIFY_WEBHOOK_URL` | (none: no alerts) | Where alerts about failing syncs are posted. `http://` or `https://`, no `#fragment`. A secret: it often contains a topic or token, and is never logged. See [Monitoring and alerts](../guide/operations.md#monitoring-and-alerts). |
| `ARCHIVUM_NOTIFY_WEBHOOK_FORMAT` | `json` | `json` (Gotify, Slack, Mattermost, Discord and generic receivers) or `ntfy` (plain text with `Title`, `Priority` and `Tags` headers). |
| `ARCHIVUM_NOTIFY_WEBHOOK_AUTHORIZATION` | (none) | Sent as the `Authorization` header, like `Bearer tk_...` for ntfy or Gotify, so the token need not be in the URL. A secret, never logged. |
| `ARCHIVUM_NOTIFY_WEBHOOK_DETAIL` | `ids` | `ids`: alerts name accounts, fills and customer groups by ID only, with no account, owner or group names, IMAP user names, folder names or error texts. `full`: with those, which sends customer data to the receiver; for receivers you run yourself. See [Detail](../guide/operations.md#detail-ids-or-full). |
| `ARCHIVUM_MAIL_URL` | (none: no alert mail) | The mail relay that sends [alert mail](../guide/email-alerts.md) to admins: `smtps://user@relay.example.com:465` (TLS from the start; port 465 if left out) or `smtp://user@relay.example.com:587` (STARTTLS required; port 587 if left out). A relay without STARTTLS, or with a certificate that does not verify, is refused. No password in the URL; no path or query. The relay is the only host alert mail goes to. Without it, Profile → Notifications is hidden. |
| `ARCHIVUM_MAIL_PASSWORD_FILE` | (none) | The file with the relay password (AUTH PLAIN), on one line; required when the URL names a user. Like the key files: a regular file that only its owner may access (mode 0400 or 0600), outside the data directory, for example `/secret-key/mail.password` in Compose's `SECRET_KEY_DIR`. A secret, never logged. |
| `ARCHIVUM_MAIL_FROM` | (none; required with the URL) | The sender of alert mail, such as `archivum <archive@example.com>`: one address, with or without a name. The relay must accept it as sender. |
| `ARCHIVUM_TRUSTED_PROXIES` | (none) | Reverse proxies whose `X-Forwarded-For` header names the client, comma-separated networks or addresses like `172.18.0.1` or `10.0.0.0/8`. The audit log records that client, and the login limits count per client (IPv6 per `/64`). Their `X-Forwarded-Proto: https` also counts, as from loopback: the session cookie is then `__Host-` and `Secure`, and HSTS is sent. From other addresses the header is ignored and a warning is logged once. Under Docker Compose a proxy on the host connects from the Compose network's gateway: set this to that address. Every listed address may claim any client address: list only the proxy. See [Behind a reverse proxy](../guide/audit-log.md#behind-a-reverse-proxy) and [Network access](./security.md#network-access). |
| `ARCHIVUM_ATTEST_KEY_FILE` | `ARCHIVUM_DATA_DIR/attest/signing.key` | The key file that signs [attestations](./cli.md#attest): an Ed25519 key and, in a key set created by 1.8.0 or newer, its ML-DSA-65 partner. Created by `attest keygen`; must have mode 0600. The attestation file, the leaves and the public keys always stay in `ARCHIVUM_DATA_DIR/attest/`, also when the key is elsewhere. Without the key, attestations are off and the web server logs it. |
| `ARCHIVUM_RETENTION_FILE_GRACE` | `168h` | How long the files of messages deleted by [retention](./cli.md#deletion) outlive their database rows. A backup (the dump first, then the files) made within it is complete, and restoring the last dump undoes a wrong deletion. At least `1h`, or `0` to remove them at the next sweep. |
| `ARCHIVUM_ATTEST_INTERVAL` | `24h` | How often the web server writes an attestation. At least `1h`; `0` turns the schedule off (`attest` still works by hand). `verify` reports `attest-stale` and `status` `overdue` when the newest attestation is older than twice this. |
| `ARCHIVUM_JOB_WORKERS` | `1` | How many [background jobs](../guide/operations.md#background-jobs) (extracting attachment text for search) the process runs at a time. For `serve` `0` to `8`; `0` runs none there, for a setup with a separate `worker`, which needs `1` to `8`. Each job at a time needs up to 224 MiB and about one core; see [Hardware and budgets](../guide/operations.md#hardware-and-budgets). Compose sets it from `WEB_JOB_WORKERS` for the web server and from `WORKER_JOB_WORKERS` for the worker service. |
| `ARCHIVUM_OCR` | `on` | `on` or `off`. On: `serve` and `worker` recognise scanned PDF attachments (no text layer) in German and English in the background, one at a time per process beside the jobs above, with up to about 300 MiB more memory while a scan is recognised; see [Background jobs](../guide/operations.md#background-jobs). Off: scans are not searchable by their content. `status` reads it for its OCR line. New in 1.12; it has no old name. Compose passes it to the web server, the worker and the CLI. |
| `ARCHIVUM_DEVICE_OFFLINE_DAYS` | `30` | After how many days without a successful check the app on a device locks its offline copy: the mail in it cannot be read until the device has checked again. A whole number from `1` to `60`; a device that is not used for 60 days has to be signed in again anyway. New in 1.16; it has no old name. Compose passes it to the web server. |
| `ARCHIVUM_OPERATOR` | (none; `./archivum` sets the host user) | Who runs a command, recorded with command line entries in the [audit log](../guide/audit-log.md). Not verified. |
| `ARCHIVUM_COMMAND` | `archivum` | Command name used in copy-paste hints. The `./archivum` wrapper sets it to `./archivum`. |

## SMTP

The SMTP server receives copies of every message from a mail server for
[smtp accounts](../guide/journaling.md). It runs in `serve` and is off unless
`ARCHIVUM_SMTP_LISTEN` is set; the other variables then require it.

| Variable | Default | Description |
|---|---|---|
| `ARCHIVUM_SMTP_LISTEN` | (none: off) | Address to listen on, like `:2525` or `127.0.0.1:2525`. In Docker, `:2525`; Compose publishes it on `SMTP_BIND:SMTP_PORT`. |
| `ARCHIVUM_SMTP_AUTH` | `required` | `required`: a mail server logs in with the [SMTP secret](./cli.md#smtp-secrets) of an smtp account, only after `STARTTLS`, and hands over mail only for that account; the certificate below is required, the allowlist optional. `off`: no login, the allowlist is required and the only gate, for a mail server on a network you control. Any other value stops the start. See [The SMTP server](./security.md#the-smtp-server). |
| `ARCHIVUM_SMTP_ALLOWED_NETWORKS` | (required with `off`) | Networks and addresses that may connect, comma-separated: `172.16.0.0/12, 192.0.2.10`. Everyone else gets `554`. With `off` this is the only gate. With `required` it is optional: empty allows any address, which then has to log in; set, a client must be in it and log in. |
| `ARCHIVUM_SMTP_TLS_CERT`, `ARCHIVUM_SMTP_TLS_KEY` | (required with `required`) | PEM certificate (with its chain) and key; both turn STARTTLS on. The files are checked for changes at most once a minute when a client connects, and a renewed pair is used without a restart. In Docker, `/tls/fullchain.pem` and `/tls/privkey.pem` from `SMTP_TLS_DIR`; see [SMTP certificate](../guide/operations.md#smtp-certificate). |
| `ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR` | `8` | With `required`: connections at once from one client address (an IPv6 address counts per `/64`), `1` to `64`; more get `421`. A mail server with one transport per smtp account opens up to 2 per account: raise it for more than 4 accounts behind one address. Refused with `off`. Exchange Online delivers from a few shared addresses: an instance with many Exchange Online tenants raises it. |
| `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` | (none: off) | Exchange Online journal reports without a login: `builtin` for the Worldwide (+GCC) sending ranges built into the server, from Microsoft's list of Microsoft 365 IP address ranges; or a comma-separated list of ranges instead, for another Microsoft cloud (GCC High, DoD, 21Vianet) or a narrower list, or the address of an Exchange Server on premises, see [Exchange Server (on premises)](../guide/journaling.md#exchange-server-on-premises). Then a client in those ranges may hand over mail without a login, only over TLS and only to a [journal address](./cli.md#smtp-secrets) of an smtp account; every other client still logs in. Only with `required`; refused with `off`. With `ARCHIVUM_SMTP_ALLOWED_NETWORKS` set, the ranges must be in it too: the server logs a warning at start for those it does not cover. Exchange Online delivers to port 25 only; see [The hosted SMTP port](../guide/operations.md#the-hosted-smtp-port) and [The SMTP server](./security.md#the-smtp-server). |
| `ARCHIVUM_SMTP_MAX_SIZE` | `50M` | Largest message accepted, in bytes or with `K`, `M` or `G` (powers of 1024), from `1M` to `1G`. Must be at least Postfix's `message_size_limit`: Postfix drops a copy the archive refuses as too large. With Exchange Online customers, at least the tenant's largest message size × 1.37 plus 1 MiB (Exchange encodes outgoing mail, and the report adds its own part): `64M` for the tenant default of 36 MB, `210M` for the maximum of 150 MB. A larger report gets `552`, and Exchange Online sends it to the tenant's alternate journaling mailbox. |
| `ARCHIVUM_SMTP_HOSTNAME` | the host name | Name in the greeting, without spaces or control characters. With `required`, the name in the certificate that mail servers connect to. Journal addresses carry it as their domain, so set it with `ARCHIVUM_SMTP_MICROSOFT_NETWORKS`; unset, the server logs a warning at start, and the web UI and the command line show a new journal address without a host name, with a note to set it. |

## Encryption at rest

The archive key (KEK) opens the keyring `ARCHIVUM_DATA_DIR/keys/keyring`,
which holds the data keys. Create both with [`encryption keygen`](./cli.md#encryption).
A configured key is checked at every start of a command that reads the
configuration. While encryption at rest is on, every command that reads or
writes message files needs a key that opens the keyring; see [The archive
key](./security.md#the-archive-key).

| Variable | Default | Description |
|---|---|---|
| `ARCHIVUM_ARCHIVE_KEY_FILE` | (none) | File holding the archive key, 32 bytes base64 (Compose: `/keys/archive.key`, from `ARCHIVE_KEY_DIR`). Preferred; a systemd credential or a Docker secret works too if group and others have no permission on it. Refused when group or others have any permission on it (0400, 0600 or 0700 are fine; 0440 or 0644 are not), when it is not a regular file, when it lies inside the data directory (also through another path to it, such as a Compose `ARCHIVE_KEY_DIR` inside `ARCHIVE_DIR`), and when it equals `ARCHIVUM_SECRET_KEY`. The error names the reason, never the key. |
| `ARCHIVUM_ARCHIVE_KEY` | (none) | The archive key itself, base64, for a secret manager that sets variables. Setting both is refused. A recovery key printed by `encryption keygen` or `add-key` can be given here to open the keyring when the key file is lost. |
| `ARCHIVUM_ENCRYPTION_AT_SETUP` | `on` | `on`: a new instance (no user, no message, no state of encryption at rest yet) turns encryption at rest on at the first start of `serve` or `worker`, before anything is archived, and does not start without an archive key (exit code 4). Without a keyring file it creates one with a slot for the archive key alone. `off`: a new instance starts without encryption at rest, **for test instances only** (CI, demos), never for a customer's; `./archivum status` says so. An instance that is not new is not affected either way. |

The archive key is separate from `ARCHIVUM_SECRET_KEY` on purpose:
losing the secret key costs the stored IMAP passwords, losing the archive key
and every recovery key costs all encrypted mail. A key file on the same disk
as `data/` protects copies and backups of `data/`, not snapshots of that disk:
move `ARCHIVE_KEY_DIR` to another disk or a secret store for real separation.

The processes that write message files (`serve`, `worker`, `sync`, `import`,
`account fill`, `reindex`) hold a session advisory lock on a database
connection of their own, so that the offline encryption commands run only
while none of them does. Connect them, and the encryption commands, to
PostgreSQL directly or through a pooler in session mode: a pooler in
transaction mode (PgBouncer `pool_mode=transaction`) breaks session locks.

## Sign-in with Microsoft and Google

Mailboxes at Microsoft (Microsoft 365, Outlook.com) and Google (Gmail,
Workspace) sign in with OAuth2 instead of a password. The variables below
are read and checked at every start; Docker Compose passes them to `web`
and to the `./archivum` commands. Each provider needs an app registered by the
operator: its client ID and secret. A provider without them is off; its
accounts then fail to sync until it is configured again.

| Variable | Default | Description |
|---|---|---|
| `ARCHIVUM_OAUTH_MICROSOFT_CLIENT_ID` | (none: off) | Client ID of the app registered with Microsoft. |
| `ARCHIVUM_OAUTH_MICROSOFT_CLIENT_SECRET` | (none) | Its client secret. A secret, never logged or shown. |
| `ARCHIVUM_OAUTH_MICROSOFT_TENANT` | `common` | The tenant of the Microsoft endpoints: `common` (work, school and personal accounts), `organizations`, `consumers`, a tenant ID or a domain name. Requires the Microsoft app. |
| `ARCHIVUM_OAUTH_GOOGLE_CLIENT_ID` | (none: off) | Client ID of the app registered with Google. |
| `ARCHIVUM_OAUTH_GOOGLE_CLIENT_SECRET` | (none) | Its client secret. A secret, never logged or shown. |

A client ID without its secret, or a secret without its ID, stops the start,
and so does a configured provider without `ARCHIVUM_PUBLIC_URL`: the
provider sends the browser back to that address plus `/oauth/callback`, which
is the redirect URI to register with the app. The address must be `https://`
with a host name, or `http://localhost`, never an IP address. The IMAP server
of such an account is fixed by its provider (`outlook.office365.com` or
`imap.gmail.com`, port 993 with TLS). The messages name variables, never a
secret. A sign-in can only be started from the web UI opened at that
address; see [Sign in with Microsoft or Google](../guide/accounts.md#sign-in-with-microsoft-or-google).
How to register the apps with Microsoft Entra and Google Cloud:
[Sign-in with Microsoft and Google](../guide/operations.md#sign-in-with-microsoft-and-google).

## Docker Compose only

| Variable | Default | Description |
|---|---|---|
| `POSTGRES_PASSWORD` | (required) | Password of the bundled PostgreSQL. |
| `COMPOSE_PROJECT_NAME` | `mail-archive` | The Compose project: the prefix of the containers, the network and the database volume. `.env.example` sets `archivum` for a new installation; one of 1.7 to 1.10 keeps the `keepia-archive` of its own `.env`, one from before 1.7 has no such line and keeps `mail-archive`, and each with it its volume. Never add it to an existing `.env` alone: see [Rename the Compose project](../guide/operations.md#rename-the-compose-project). |
| `ARCHIVUM_DB_NAME` | `mailarchive` | The name of the bundled PostgreSQL's database and of its role. `.env.example` sets `archivum` for a new installation; one of 1.7 to 1.10 keeps `keepia_archive` (its own line, under this name or its old name `KEEPIA_ARCHIVE_DB_NAME`), one from before 1.7 keeps `mailarchive`. Read only when the database volume is empty, so changing it later renames nothing: the services then fail to connect. Backups are named after it (`<name>-<time>.dump`). |
| `ARCHIVUM_PGDATA_VOLUME` | `<project>_pgdata` | The Docker volume of the database. Set only to keep the old volume after renaming the Compose project (`mail-archive_pgdata`, `keepia-archive_pgdata`); old name `KEEPIA_ARCHIVE_PGDATA_VOLUME`; see [Rename the Compose project](../guide/operations.md#rename-the-compose-project). |
| `ARCHIVE_DIR` | `./data` | Host directory mounted as `/data`. |
| `SECRET_KEY_DIR` | `./secret-key` | Host directory mounted read-only as `/secret-key` into the web server and the CLI, not the worker. Put the secret key there as `secret.key`, owned by the container user (UID 65532) with mode 0400, and set `ARCHIVUM_SECRET_KEY_FILE=/secret-key/secret.key` instead of `ARCHIVUM_SECRET_KEY`. Keep it out of `ARCHIVE_DIR`. |
| `ARCHIVE_KEY_DIR` | `./keys` | Host directory mounted read-only as `/keys` into the web server, the worker and the CLI, and writable only by `./archivum encryption keygen` and `./archivum encryption rotate-key`. The default lies in the Compose project directory, next to `./data` on the same disk; keep it out of `ARCHIVE_DIR`, and move it to another disk or a secret store for real separation. |
| `WEB_BIND` | `127.0.0.1` | Address the web UI is published on. `0.0.0.0` for all interfaces, or a LAN or Tailscale address. See [Network access](./security.md#network-access). |
| `WEB_PORT` | `8080` | Port of the web UI. |
| `POSTGRES_PORT` | `5432` | Port of PostgreSQL on `127.0.0.1`, for backups and development. |
| `SMTP_BIND` | `127.0.0.1` | Address the SMTP port for journaling is published on. A mail server on another machine needs a reachable address here: `0.0.0.0` for a hosted instance with `ARCHIVUM_SMTP_AUTH=required`; with `off`, also that machine in `ARCHIVUM_SMTP_ALLOWED_NETWORKS`. |
| `ARCHIVUM_IMAGE` | the bundle's version; `archivum:local` in a clone | The image of the web server and the CLI. In a [release bundle](../guide/getting-started.md#install) it defaults to `ghcr.io/pklnx/archivum:<version>`; an image of 1.10 or older does not start with this `docker-compose.yml`, see [Upgrading from keepia Archive](../guide/operations.md#upgrading-from-keepia-archive); see [Versions](../guide/operations.md#versions). A value set in `.env` stays when you extract a newer bundle; see [Upgrades](../guide/operations.md#upgrades). `./archivum restore-dump` needs the image of the same release as `./archivum`. In a clone of the repository the image is built locally under this name. |
| `COMPOSE_PROFILES` | (none) | `worker` starts the optional [worker service](../guide/operations.md#background-jobs) for background jobs with the other services. |
| `WEB_JOB_WORKERS` | `1` | `ARCHIVUM_JOB_WORKERS` of the web server; `0` with the worker service. |
| `WORKER_JOB_WORKERS` | `1` | `ARCHIVUM_JOB_WORKERS` of the worker service, `1` to `8`. |
| `WORKER_GOMEMLIMIT` | `384MiB` | Go's soft heap limit in the worker service: its `mem_limit` (768 MiB) minus 128 MiB per job at a time minus 192 MiB for OCR minus 64 MiB. With `ARCHIVUM_OCR=off`: `576MiB`, `448MiB` for two jobs at a time. |
| `SMTP_PORT` | `2525` | Port of the SMTP server on the host. Compose always binds this port on the host; the container accepts connections only when `ARCHIVUM_SMTP_LISTEN=:2525` is set. `587` for a hosted instance: many networks block outgoing connections to port 25, but not to 587. Exchange Online needs port 25 as well: `docker-compose.smtp25.yml` publishes it on `SMTP_BIND` (see [The hosted SMTP port](../guide/operations.md#the-hosted-smtp-port)). |
| `SMTP_TLS_DIR` | `./tls` | Host directory with the SMTP certificate and key, mounted read-only as `/tls` into the web server by `docker-compose.smtp.yml`. Use that file with every command that starts the web server, most simply with `COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml` in `.env`. The key must be readable by the container user (UID 65532). See [SMTP certificate](../guide/operations.md#smtp-certificate). |

The published ports listen on `127.0.0.1` only unless `WEB_BIND` or
`SMTP_BIND` is set.
Changes to `.env` take effect with `docker compose up -d web` (`docker compose up -d web worker` with the worker service).

Compose passes `ARCHIVUM_SYNC_INTERVAL`, `ARCHIVUM_SYNC_INTERVAL_MIN`, `ARCHIVUM_RECONCILE_INTERVAL`,
`ARCHIVUM_ALERT_AFTER_FAILURES`, the four `ARCHIVUM_NOTIFY_WEBHOOK_*`
and the three `ARCHIVUM_MAIL_*` variables to both the web server and the
CLI (`./archivum`), so `./archivum sync` from cron reconciles and sends alerts and alert
mail too. The worker service gets none of them: it sends no alert mail.

Compose passes the four IMAP limits (`ARCHIVUM_FILL_MAX_FOLDER_MESSAGES`,
`ARCHIVUM_RECONCILE_MAX_MESSAGES`, `ARCHIVUM_IMAP_MAX_FOLDERS`,
`ARCHIVUM_IMAP_IDLE_TIMEOUT`) to both as well, so `./archivum sync`, `./archivum fill`
and `./archivum account add` use the same limits as the web server.
`ARCHIVUM_IMAP_ALLOWED_NETWORKS` goes to both too.

Compose passes the four storage settings (`ARCHIVUM_STORAGE_QUOTA`,
`ARCHIVUM_STORAGE_WARN_PERCENT`, `ARCHIVUM_STORAGE_SMTP_OVERFLOW_PERCENT`,
`ARCHIVUM_MIN_FREE_DISK`) to both as well, so `./archivum sync`, `./archivum import`
and `./archivum fill` pause at the same limits as the web server, and
`./archivum group set-quota` checks against the same instance quota.

Compose passes the two `ARCHIVUM_ATTEST_*` variables to both as well, so
`./archivum attest` uses the same key as the web server, and the two
`ARCHIVUM_ARCHIVE_KEY*` variables to the web server, the worker and the CLI.

Compose passes the `ARCHIVUM_SMTP_*` variables to the CLI too, so that
`./archivum account add-smtp` can tell whether the web server receives mail, and
`./archivum account smtp-secret --journal-address` whether Exchange Online can
deliver to the new address.

Invalid values stop the server and every command at start, with a message
naming the variable. Messages about the webhook URL never repeat it.
