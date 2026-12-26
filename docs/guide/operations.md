# Backups and upgrades

This page is for the operator, who runs the instance and its host. Users do
not run any of these commands. What they see of it: an
[export](#exporting-mail) they asked for, the [banner](./web-ui.md#sync-problems)
in the web UI when an account keeps failing, the
[GoBD export](#gobd-export) for a tax audit, and the
[one-time steps](#one-time-steps) an upgrade may bring (for example
attachment text of older mail that becomes searchable only after a while).

## Backups

A complete backup has three parts, made in this order:

1. **The database:**
   ```sh
   ./archivum backup ./backups
   ```
   This writes `backups/<database>-<time>.dump` (made with `pg_dump` inside
   the database container, so it always matches the server version) and
   `backups/BACKUP-NOTE.txt` with the restore steps. `<database>` is the
   name of the installation's own database (`POSTGRES_DB` of the database
   container): `mailarchive` in a Compose installation from before 1.7, so
   its file names and cleanup jobs stay as they were, `keepia_archive` in
   one of 1.7 to 1.10, `archivum` in a new one (`ARCHIVUM_DB_NAME`). With
   [encryption at rest](#encryption-at-rest) on, the dump is encrypted
   instead, see [Encrypted backups](#encrypted-backups). Without Docker
   Compose, `archivum backup DIR` does the same with the `pg_dump` in
   `PATH` and also names the files after its own database, which from 1.7
   on changes their prefix where that database is not called
   `mailarchive`; see [Backups without Docker](#backups-without-docker) for
   the names and for what `pg_dump` gets.
2. **The archive directory** (`data/`, or `ARCHIVE_DIR`): the message files.
   Copy it **after** the dump. Files are only added, so a copy made later
   covers every message in the dump.
3. **The secret key** from `.env` (`ARCHIVUM_SECRET_KEY`), kept
   separately, for example in a password manager. It is not in the dump or
   the note. Without it, archived mail stays readable, but every IMAP
   password and every 2FA setup has to be entered again.

A backup taken while `./archivum migrate` runs is consistent, but holds only the
migrations committed when the dump started. `BACKUP-NOTE.txt` names the last
migration committed when its text was made, before the dump started, so the
dump can hold later migrations than the note names. While a migration runs,
the dump can also wait for it or fail on its table locks. After a restore,
`./archivum migrate` applies the rest. Back up before `./archivum migrate`, not while it
runs.

With an [attestation key](./tamper-evidence.md), `backup` first writes an
attestation, so that the dump holds the newest one. The data directory, and
so every backup, contains the private signing key in `data/attest/`. The
copies of `attestations.jsonl` and `signing.pub` kept off the host are
separate from the backup; see [Tamper evidence](./tamper-evidence.md#what-you-do).

Files are only added, with one exception: the files of messages deleted by
[retention](../reference/cli.md#deletion) are removed after a grace period
(`ARCHIVUM_RETENTION_FILE_GRACE`, default 7 days). A backup made within
it is complete; keep the period longer than the time between a dump and the
copy of the data directory.

Without [encryption at rest](#encryption-at-rest) the message files
(`.eml`) and the dumps are **not** encrypted on disk: keep both on an
encrypted volume; FileVault on macOS does this by default. With it, both
are encrypted (`.enc`, `.dump.enc`), and the keyring in `data/keys/` is
wrapped under the archive keys.

The files alone do not record where each message was found or which
accounts exist, so back up both the files and the database.

A nightly backup with cron, which also deletes dumps older than 30 days and
checks the archive once a week. The `find` pattern must match the name of
the installation's database: `mailarchive-*` in a Compose installation from
before 1.7, `keepia_archive-*` in one of 1.7 to 1.10, `archivum-*` in a new
one, see [Backups](#backups) and,
without Docker, [Backups without Docker](#backups-without-docker):

```sh
30 2 * * * cd /path/to/your/installation && ./archivum backup ./backups && rsync -a --delete ./data/ /backup/archivum-data/ && find ./backups -name 'archivum-*' -mtime +30 -delete
0 4 * * 0 cd /path/to/your/installation && ./archivum verify > /tmp/archivum-verify.log 2>&1 || echo "archivum verify: see /tmp/archivum-verify.log"
```

On Linux the files in `data/` belong to UID 65532 (the container user), so
copy them as root or with `sudo`.

### Backups without Docker

`archivum backup DIR` names its files `<database>-<time>.dump` (with
encryption at rest `<database>-<time>.dump.enc` and
`<database>-<time>.keyring`), as `./archivum backup` does. `<database>` is the
database the app connects to: the one in `ARCHIVUM_DATABASE_URL`, or
`PGDATABASE` where the URL names none. A name that is not a plain file name
(none at all, one that starts with `.` or `-`, or one with characters other
than letters, digits, `_`, `.` and `-`) gives `backup-<time>` instead.
Before 1.7 these files were always called `mailarchive-<time>`; from 1.7
on, an installation whose database has another name gets that name as
prefix. A cleanup job such as
`find ./backups -name 'mailarchive-*' -mtime +30 -delete` then no longer
matches, and old backups pile up unnoticed: change its pattern to the new
prefix, for a database `archive` to `-name 'archive-*'`, and delete the
last `mailarchive-*` files by hand once they are no longer needed.

Without Docker Compose, `archivum backup DIR` runs the `pg_dump` in
`PATH`, and `archivum restore-dump FILE` the `pg_restore` in `PATH`,
each at least of the server's major version. They get exactly this, so no
secret of the app reaches them, and they get the TLS and authentication
settings of the app's connection, with GSSAPI encryption off, or the
command refuses to run (see below):

- **Host, port, user, database and password** as the app's own connection
  resolves them: from `ARCHIVUM_DATABASE_URL`, and for what it leaves
  out from `PGHOST`, `PGPORT`, `PGUSER`, `PGDATABASE` and `PGPASSWORD` of
  the process, the password also from `PGPASSFILE` (by default
  `~/.pgpass`). A list of hosts keeps its order. The password is passed in
  the environment, never on the command line.
- **The TLS and authentication settings, from `ARCHIVUM_DATABASE_URL`
  only:** `sslmode` (also as the URL alias `ssl=true`), `sslrootcert`,
  `sslcert`, `sslkey`, `sslsni`, `sslnegotiation`, `sslcertmode`,
  `target_session_attrs`, `channel_binding` and `require_auth`. A key given twice counts with its
  last value, as for the app. Where the app's driver derives the mode from
  another key, the tools get that mode too: `sslnegotiation=direct` without
  `sslmode` is `require`, and `sslrootcert=system` is always `verify-full`.
  What the URL leaves out, the tools get named explicitly with the value
  the app takes, so that it does not depend on the libpq version's own
  defaults: `prefer`, `sslsni=1`, `sslcertmode=allow`, and for `sslrootcert`, `sslcert` and
  `sslkey` the files the app looks at, `$HOME/.postgresql/root.crt`,
  `postgresql.crt` and `postgresql.key` (a file that does not exist is
  not used, by the app or the tools — but with `sslmode=verify-ca` or
  `verify-full` a missing root certificate makes the command refuse
  instead; see below). Only an empty `require_auth` is
  left out, which means the same in every libpq version.
- **`PGGSSENCMODE=disable`,** always: libpq built with GSSAPI would
  otherwise prefer GSSAPI encryption to TLS, whatever `sslmode` says,
  where Kerberos credentials and the server allow it. The app never uses
  it, and a `PGGSSENCMODE` of the process cannot turn it on.
- **These variables of the process,** when set: `PATH`, `HOME`, `TMPDIR`,
  `TZ`, `LANG`, `LC_ALL`, `LC_CTYPE`, `LC_MESSAGES`, `LD_LIBRARY_PATH`,
  `SSL_CERT_FILE`, `SSL_CERT_DIR`, `OPENSSL_CONF`, `KRB5CCNAME` and
  `KRB5_CONFIG`.

Nothing else is passed on: no `ARCHIVUM_*` or `MAIL_ARCHIVE_*` variable, no other `PG*`
variable of the process (such as `PGAPPNAME` or `PGCONNECT_TIMEOUT`), and
no other parameter of the URL (such as `sslcrl` or `connect_timeout`). The
tools apply these settings with libpq and OpenSSL (`OPENSSL_CONF`
included), the app with Go's TLS: the settings are the same, the TLS
libraries are not.

Both commands refuse before `backup` writes its audit entry or anything
into `DIR`, before `restore-dump` decrypts the dump, and before either runs
`pg_dump` or `pg_restore`, when:

- the process sets `PGSSLMODE`, `PGSSLROOTCERT`, `PGSSLCERT`, `PGSSLKEY`,
  `PGSSLSNI`, `PGSSLNEGOTIATION`, `PGSSLCERTMODE`, `PGTARGETSESSIONATTRS`,
  `PGCHANNELBINDING` or `PGREQUIREAUTH`, and the URL does not set the same
  key: the app would use it, the tools would not get it. Move it into the
  URL, for example
  `postgres://mailarchive@db.example/mailarchive?sslmode=verify-full&sslrootcert=/etc/ssl/db-ca.pem`;
- `PGSERVICE`, `PGSERVICEFILE` or `PGSSLPASSWORD` is set, or the URL sets
  `service`, `servicefile` or `sslpassword`: a service would give the tools
  other settings than the app, and the password of a client key could only
  reach them on the command line. Put the settings into the URL, and use a
  client key without a password;
- `HOME` is not set, the connection uses TLS and the URL does not name
  `sslrootcert`, `sslcert` and `sslkey`: the app then looks for no
  certificate file, libpq in the home directory of the user account;
- `$HOME/.postgresql` holds `postgresql.crt` without `postgresql.key`,
  which the app ignores and libpq refuses; a lone `postgresql.key` is
  ignored too and left out, whatever `sslmode`, so it does not block the
  commands;
- `sslmode` is `verify-ca` or `verify-full` with no root certificate:
  neither `sslrootcert` in the URL nor `$HOME/.postgresql/root.crt`.
  The app still verifies with the operating system's root certificates,
  but libpq refuses at connect time. Put a CA file into `sslrootcert`,
  or use `sslrootcert=system` for the system trust store (libpq 16 or
  newer);
- the URL sets `ssl` to anything but `true`, or a keyword/value string
  (`host=… sslmode=…`) sets `ssl` at all: use `sslmode`;
- the URL sets `sslnegotiation=direct` with `sslmode=allow` or `disable`,
  which libpq refuses;
- the settings the tools would get do not give the same connection
  attempts as the app's connection (hosts, ports, TLS and its certificates,
  the client certificate each attempt sends, `sslcertmode`,
  `target_session_attrs`, `channel_binding`, `require_auth`). The client
  certificate is compared by what the app's driver would send: the
  command runs the driver's connect for each TLS attempt, of the app and
  of the tools, against a TLS server inside the process, stops after the
  handshake and compares the certificates received, so the same file
  under another name passes and another certificate does not. Nothing
  leaves the process. An example is
  an empty `sslrootcert=` while `~/.postgresql/root.crt` exists: the app
  reads it as no root certificate, libpq as that file;
- `pg_dump` or `pg_restore` is too old for a setting, which it would ignore
  without an error: `sslnegotiation=direct` needs 17, `require_auth`,
  `sslrootcert=system` and `sslcertmode` other than `allow` need 16.

The error names the variable or key, never its value. With Docker Compose
none of this applies: `./archivum` runs the tools in the database container.

### Encrypted backups

While encryption at rest is on (or an `encryption` change is unfinished),
`./archivum backup` encrypts the dump while `pg_dump` writes it; the plaintext
dump only passes through a pipe and never reaches a disk. It writes:

- `<database>-<time>.dump.enc`, in the format of the message files, under
  the keyring's current data key;
- `<database>-<time>.keyring`, a copy of the keyring the dump opens with,
  wrapped under the archive keys like the one in `data/keys/`: safe to keep
  with the backup, useless without a key;
- `BACKUP-NOTE.txt`, which names the dump, the keyring copy and the
  fingerprints of the keys that open it (archive key and recovery keys),
  never a key.

Without the archive key, `backup` refuses: a dump is never written in
plaintext while encryption is on. If `pg_dump` fails, nothing is written.
Only an encrypted dump is authenticated, so on an archive with encryption at
rest `restore-dump` refuses a dump without encryption unless you pass
`--plaintext` (see [Restore](#restore), step 2).
To read a dump the **archive key that was current when it was made**, or a
recovery key of that time, is needed: a key removed later still opens it,
and a key added later does not. Keep the old keys as long as such backups
exist (see [Key custody](#encryption-at-rest)).

By hand, without `restore-dump`, an encrypted dump is read with
`unseal-stream`, which writes the plaintext dump to standard output, for
example into `pg_restore --list`:

```sh
archivum unseal-stream --keyring <database>-<time>.keyring < <database>-<time>.dump.enc
```

Exports are not encrypted; an export written inside the data directory
gets a warning, see [Exporting mail](#exporting-mail).

### Checking the archive

`./archivum verify` checks the attestations, hashes every archived file again and
looks for files without a database row. Exit code `0` means all is well; see
the [command reference](../reference/cli.md#verify) for the findings.

- **`missing` or `corrupt`:** the listed messages are damaged. Restore their
  files from a backup of the data directory; the path is the same there. A
  sync does not fetch them again, because it only fetches messages newer
  than the last one it archived. Without a backup, the message's details and
  search text stay, but it cannot be opened or exported.
- **`orphan` or `stale-temp`:** usually left by an interrupted sync. A later
  sync adopts orphans that are still on the server.
  `./archivum verify --fix-orphans` moves the rest to `data/orphans/<time>/`;
  delete that directory once you are sure nothing in it is needed.
- **`removed`, `unattested`, `attestation`, `attest-file`, `chain`:** an
  attested message is gone or the chain was changed. See
  [Tamper evidence](./tamper-evidence.md#findings). After a restore, `removed`
  lists the messages the restore lost.
- **`attest-stale`:** the web server has not written an attestation for
  twice `ARCHIVUM_ATTEST_INTERVAL`; look at its log.

### Restore

1. Put `ARCHIVUM_SECRET_KEY` back into `.env` and, with encryption at
   rest, the archive key file into the keys directory
   (`ARCHIVUM_ARCHIVE_KEY_FILE`). The key opens the dump, and it is
   also what tells `restore-dump` that this archive uses encryption at rest,
   so that a dump without encryption put in place of the encrypted one is
   refused (step 2). Copy the data directory back to `data/`
   (or `ARCHIVE_DIR`). On Linux the files must belong to UID 65532 again:
   `sudo chown -R 65532:65532 data` (for rootless Docker, see
   [Linux hosts](./getting-started.md#linux-hosts)). Stop the web server and
   the worker: `docker compose stop web worker`.
2. Load the dump into a new, empty database:
   ```sh
   docker compose exec -T postgres sh -c 'dropdb -U "$POSTGRES_USER" --force "$POSTGRES_DB"'
   docker compose exec -T postgres sh -c 'createdb -U "$POSTGRES_USER" "$POSTGRES_DB"'
   ./archivum restore-dump backups/<database>-<time>.dump.enc
   ```
   (or the `.dump` of an archive without encryption). The first two lines
   take the database's name from the container (`mailarchive`,
   `keepia_archive` or `archivum`, see [Backups](#backups)); a dump of any
   of these names restores into any. It runs `pg_restore`
   in the database container in one transaction; an encrypted dump is
   decrypted on its way there with the keyring copy next to it. A damaged or
   cut dump is refused, and the database stays empty.

   Only an encrypted dump is authenticated: whoever can write the backup
   location decides what a dump without encryption holds, and `pg_restore`
   runs it as the database superuser. So `restore-dump` refuses a dump
   without encryption, before anything is restored, when the archive shows
   any sign of encryption at rest: an archive key is configured, the data
   directory has a keyring (`data/keys/keyring`), the file name ends in
   `.enc`, or a keyring copy lies next to the dump. The message lists the
   signs it found. Nothing in the backup location can lift this. If the
   dump is one you expect without encryption (a backup from before
   `encryption enable` or after `encryption disable`), check where it came
   from first, then pass `--plaintext`:
   `./archivum restore-dump --plaintext backups/<database>-<time>.dump`.
   `--plaintext` on an encrypted dump is refused. On an archive without any
   of these signs, a `.dump` is restored without the flag, as before; keep
   such backups where only you can write. `restore-dump`
   refuses a database that holds anything: `pg_restore --clean` cannot
   replace this schema (it cannot drop the partitions of the audit log), so
   a restore over the old database would fail half-way or mix both. Without
   Docker Compose: `archivum restore-dump FILE`, with `pg_restore` in
   `PATH`, into a database made with `dropdb --force` and `createdb`. It
   refuses while a writer runs, and holds the writers lock and the
   migration lock until it has reconciled: a web server or worker that
   starts meanwhile waits for the restore instead of migrating the empty
   database with [start-up migrations](#start-up-migrations) on, and then
   checks the restored schema (and migrates a dump older than this version
   when they are on); a cron `./archivum sync` that starts meanwhile refuses to
   start and is retried by the next cron run.
3. `./archivum migrate`, then `./archivum attest` if attestations are on (it imports
   the attestations written after the dump, before anything archives; see
   [Restore](./tamper-evidence.md#restore-from-a-backup)), then `./archivum sync`,
   then `./archivum verify`.

**Interrupted** (Ctrl-C, a lost terminal): `pg_restore` in the database
container may still finish after `./archivum` ended, without the reconciliation.
Run `./archivum status`. If the database holds the dump, run
`./archivum restore-dump --reconcile-only`; otherwise recreate the empty database
and start the restore again.

Files newer than the dump show up as orphans. The sync adopts those still on
the server. Others came from mail deleted on the server since the dump: they
are the only copy, so look at them before `--fix-orphans` moves them aside.

**What `restore-dump` reconciles.** The dump and the data directory each
hold a copy of the keyring, the dump also the state of encryption at rest,
and the two can be of different ages. After loading the dump, `restore-dump` brings them
together and prints each step:

- The newer keyring (by its generation) wins and is written to the other
  copy: a recovery key added with `encryption add-key` after the backup is
  in the newer keyring file and stays. The data keys of both copies are
  kept, so files encrypted under a key only one copy knows stay readable.
  A keyring of another archive is refused before anything is restored when
  a keyring copy lies next to the dump, encrypted or not; for a dump
  without encryption and without a copy next to it, only after loading it,
  since its keyring copy is in the dump. Restore that dump into a new
  database again with the right data directory.
- A dump that says off next to a data directory with encrypted files (a
  backup from before `encryption enable`, restored with `--plaintext`)
  gives the state `encrypting`: run `./archivum encryption enable` before
  anything else starts; it finishes in one quick pass.
- A missing keyring file is rebuilt from the dump.
- Devices with an offline copy sync it again from the start: the database is
  older than what they hold. `restore-dump` does this first, also when it
  then asks for a migration, and with `--reconcile-only`. The devices keep
  the files and texts that are still in the archive.

For a dump older than the schema of this version, it says to run
`./archivum migrate` and then `./archivum restore-dump --reconcile-only`; the web
server does the same reconciliation at its start.

**Restored without `restore-dump`.** A web server that starts on a dump
loaded by hand into another PostgreSQL cluster, or into a newly created
database, notices it and has the devices sync again. So does the first
start after a major upgrade of PostgreSQL, with `pg_upgrade` or a dump: the
new cluster has another identity, and every device syncs its offline copy
again once. After a volume
snapshot, a point-in-time recovery, or data replaced inside the same
database it cannot always notice: with the web server and the worker stopped,
run

```sh
./archivum device-feed reset
```

before you start them. After every restore, also check the settings that
came back with the backup: devices, API keys and sessions revoked since then
are valid again, and the settings of the customer groups are those of the
backup.

## Exporting mail

Exports run only on the command line, so the operator runs them, for example
at a user's request. The web UI has no export. `export` writes archived mail
in a format mail clients import:

```sh
./archivum export --user anna --format mbox --out /data/export/anna
```

With Docker Compose the output directory must be under `/data`; the example
writes to `./data/export/anna` on the host. On Linux the files belong to
UID 65532: `sudo chown -R "$USER" data/export/anna` makes them yours.

| Format | Result | Import |
|---|---|---|
| `mbox` | One `.mbox` file per folder: `anna/<account>/<folder>.mbox` | Thunderbird: add-on *ImportExportTools NG*, then *Import mbox file*. Apple Mail: *File, Import Mailboxes*, *Files in mbox format*. |
| `maildir` | One Maildir per folder with read, answered and flagged marks | Mail servers (Dovecot) and clients such as mutt or NeoMutt. |

Exports are **not encrypted**; the files are readable only by their owner.
Delete them once imported. With encryption at rest on, an export inside the
data directory would put plaintext where everything else is encrypted, so
`export` warns about it; write it to `/export` instead (`EXPORT_DIR` on the
host, default `./export`). `verify` ignores the `export/` directory. Every
export is in the [audit log](./audit-log.md) as `data.export`.

## GoBD export

For a tax audit, a customer asks the operator for their records in a
machine-readable form ("Datenüberlassung", GoBD Rz. 167). `export --format
gobd` writes them: the original messages, CSV tables with an `index.xml`
description, a checksum manifest and a statement signed with the
attestation key. The format, the flags and the exit codes are in the
[command line reference](../reference/cli.md#export-format-gobd); what the
customer receives and checks is in [GoBD export](./gobd-export.md). The export
runs only on the command line; there is no download in the web UI.

**One export per customer.** Every export covers one customer group, and
the operator names it: with two or more groups, `--group NAME` is required,
and the export refuses a selection outside it. To find a customer's users,
`./archivum user list` shows each user's GROUP, `./archivum group list` the groups.

```sh
# The whole customer, one year:
./archivum export --format gobd --group "Meier GmbH" --since 2025-01-01 --until 2025-12-31 \
  --out /export/meier-2025 --requested-by "Huber (Steuerberater), mail of 2026-11-02"
# Some users, as a ZIP:
./archivum export --format gobd --user anna --user ben --group "Meier GmbH" --out /export/meier-anna-ben.zip
# What a legal hold for the audit covers (it can keep more, see the --hold option):
./archivum export --format gobd --hold 3 --group "Meier GmbH" --out /export/meier-hold-3
# Exactly what an auditor grant covers (the ID from ./archivum auditor list):
./archivum export --format gobd --grant 12 --group "Meier GmbH" --out /export/meier-grant-12
```

- **A mixed selection is refused**, never filtered: `the selection spans
  customer groups: anna (Meier GmbH), kim (Schulz KG); one export covers one
  customer group`. Split the request into one export per customer.
- **Name groups after the customer's legal entity** ("Meier GmbH"), never
  with internal notes: the group's name and id are in the signed
  `STATEMENT.txt` and in `README.txt`, which the customer and the tax office
  read.
- **A legal hold export** needs a hold that names a user, an account or a
  group; a hold over every customer is refused. Only `--hold` exports fill
  the `holds` column, and only with holds that name the customer's users,
  accounts or group; holds that cover several customers are not listed.
- **An auditor grant export** covers exactly the grant's accounts, folders
  and message period, also of a grant that has not started or has ended;
  a revoked one is refused. Both audit entries carry the grant and its
  owner, so the owner sees the export in their Log, as the operator's.
- **Exit 3** means a selected user or account moved to another group while
  the export ran. The export is complete as of its snapshot, before the
  move; check with the customer before handing it over.
- **Interrupted?** Run the same command with `--resume`; the directory
  `OUT.partial` keeps what was written. It refuses when the selection's
  group changed since the export started: start a new export then. A
  `.partial` left over without a resume blocks a new export to the same
  path; remove it with `rm -r`.
- **Files missing (exit 1):** the export lists them in `missing.csv`, says
  `complete no`, and the missing messages are named on stderr. Run
  [`verify`](#checking-the-archive) to see where they were.

**Where it is written.** With Docker Compose, `/export` in the container is
`EXPORT_DIR` on the host (default `./export`), outside the data directory,
so the export never lands in backups of `data/` or under its encryption at
rest. `./archivum export` makes a fresh `EXPORT_DIR` writable for the container
user, as `migrate` does for `data/`. On Linux the files belong to UID 65532:
`sudo chown -R "$USER" export/meier-2025` makes them yours, for example to
copy them onto a medium.

**The hosted path, honestly.** The operator handles the customer's mail in
plaintext while exporting: the export is not encrypted, and whoever runs
the command can read it. So:

- Export only on a request of the customer (its admin), and record who
  asked with `--requested-by`. Both audit entries (`data.export`,
  `data.export_done` with the SHA-256 of `SHA256SUMS`) are recorded under
  the customer's group, so `./archivum audit --group "Meier GmbH"` and the Log's
  Group filter show the customer's exports.
- Send the export only to the customer's admin (for `--grant`: the grant's
  owner), over a channel you agreed with them: an encrypted archive with the
  password on another channel, or a medium handed over in person. Give them
  the `manifest_sha256` from the output (`SHA256SUMS ...`) separately, so
  they can check what arrived.
- Delete your copy when the customer confirms it arrived:
  `rm -r export/meier-2025`.
- The shell on the host is not a customer interface: customers never get
  access to it or to the `export` directory.

**While it runs** the export reads in one database snapshot. It takes no
locks, so users, logins and group moves go on; but PostgreSQL's vacuum
cannot clean up rows that changed after the snapshot began until the export
ends, which matters only for exports of several hours on a busy instance.
Mail archived during the export is not in it. Before writing, it checks the
free space (the messages, about 1 KiB of tables per message, plus 2 %).

**Budget on the 4 GB / 2 core target.** One process, one core, one database
connection; the Go heap's soft limit is 256 MiB (`GOMEMLIMIT` overrides it).
Measured with 4,000 messages of 50 KB (200 MB) on 2 cores, the files in the
page cache:

| Output | Messages per second | Mail per second | Peak memory (RSS) |
|---|---|---|---|
| Directory | about 3,700 | about 180 MB/s | 34 MB |
| ZIP (Deflate) | about 1,700 | about 85 MB/s | 43 MB |

Heap growth over 10,000 messages is about 1.5 MiB (a test checks it stays
below 64 MiB). A ZIP keeps about 300 bytes per entry until it is closed, so
it holds at most 200,000 messages (about 200 MB of memory then); larger
selections go into a directory or are split by year. From disk instead of
the page cache, and on network storage, expect 2 to 4 times slower: about
5 to 15 minutes per 100,000 messages.

## Encryption at rest

With encryption at rest, every message file is stored encrypted
(`messages/ab/cd/<sha256>.enc`) under an archive key the operator holds,
apart from the data. What it protects, and what it does not, is in
[Security](../reference/security.md#the-archive-key). The database is not
encrypted by it; the mail content of an account is sealed there only with
[content encryption](#content-encryption-per-account), which needs
encryption at rest on.

**Key custody is the operator's job, and these steps are mandatory.** The
archive key and every recovery key are the only way to read the encrypted
mail, backups included: nobody, not the app's developers either, can
recover it without them.

- Create the key with `./archivum encryption keygen` and set
  `ARCHIVUM_ARCHIVE_KEY_FILE` (see [Getting started](./getting-started.md#the-archive-key)).
- Keep the recovery key it prints offline, apart from the host and the
  backups (a password manager, or paper in a safe). `encryption add-key`
  adds another one; [Changing keys](#changing-keys) covers replacing them.
- Back up the key file apart from `data/` and its backups, and check after
  every change that `./archivum encryption status` shows the configured key
  opening the keyring.

### Turning it on

A **new instance** turns it on before it archives anything. Started from
configuration, the web server or the worker does it at its first start,
with the configured archive key, and refuses to start without one (see
[Start from configuration](./getting-started.md#start-from-configuration));
`ARCHIVUM_ENCRYPTION_AT_SETUP=off` is for test instances only. Set up
from the command line, `./archivum encryption enable` on the empty archive only
records the state (see [Getting started](./getting-started.md#the-archive-key)).

An **existing archive** is converted offline, in one maintenance window:
nothing may write message files while it runs.

1. Back up the database and the data directory ([Backups](#backups)).
2. Create the key (above), if not done yet.
3. Stop everything that writes: `docker compose stop web worker`, and pause
   cron jobs that run `./archivum sync`, `import`, `account fill`, `reindex`,
   `verify` or the retention commands.
4. Run `./archivum encryption enable`. It prints the percentage, the files per
   second and the time left.
5. Start again: `docker compose up -d`.

While it runs, the web UI, the IMAP syncs and the SMTP receiver are down.
IMAP syncs catch up afterwards; mail servers retry an SMTP delivery for
days, so journaled mail arrives once the receiver is back. On a shared
instance this is **one maintenance window for all customers at once**:
announce it to all of them. The window cannot be split: until the command
has finished, the web server and the worker refuse to start.

The command refuses to start while a writer runs and names it (for example
`"mail-archive writer serve" (pid 812)`), and while verify, a retention
sweep or a purge holds the blob lock. It needs a direct connection to
PostgreSQL or a session-mode pool: a transaction-mode pooler (PgBouncer
`pool_mode=transaction`) breaks the locks it and the writers rely on.

**Interrupted** (Ctrl-C, a lost connection, a crash, a reboot), it resumes:
run `./archivum encryption enable` again. It records its position after every
batch, and `./archivum status`, from another terminal or after an interruption,
shows the unfinished change, its progress and the command that finishes it.
Running `./archivum encryption disable` instead turns back.

How it converts, in batches of 200 files or 256 MiB:

- Each file of the batch is encrypted into `tmp/`, synchronized to disk,
  read back in full and checked against its SHA-256, then linked under its
  `.enc` name. Only after the batch's directories are synchronized are the
  `.eml` files unlinked. A crash at any point leaves every message readable,
  and the rerun completes the batch.
- Files that verify moved to `orphans/` are encrypted too, so no plaintext
  of a message is left in `data/`. Nothing writes while the command runs,
  so every file in `tmp/` is left by an interrupted write, whatever its
  age: it is moved to `orphans/<time>/tmp/` and encrypted there. A later
  `enable`, with encryption already on, does the same for files left in
  `tmp/` since.
- A plaintext file whose content does not match its name is never
  encrypted: it stays as it is, in `messages/` or in `orphans/`, the
  command lists it, and `verify` reports the one in `messages/`. Restore a
  good copy from a backup, or delete it once checked.
- Encryption is on only after a full pass from the start has found nothing
  left to convert; the end of a resumed run makes that pass too. It only
  reads directories, so it is quick.

**Downtime and budget.** Measured with the test `TestConvertGate` in
`internal/archive` (50 KB files; the gate needs at least 50 files/s), on
the development container limited to 2 cores, local SSD shared with other
jobs:

| Files | Downtime (measured rate) | Downtime (at the gate's 50 files/s) |
|---|---|---|
| 10,000 | about 15 s to 1 min | about 3.5 min |
| 100,000 | about 2.5–9 min | about 35 min |
| 1,000,000 | about 25–90 min | about 5.5 h |

The rate was 186–733 files/s; the disk's `fsync` sets it, not the CPU.
Network block storage is slower: plan 1–3 hours per 1,000,000 files there.
Only distinct files count; mail that several accounts or customers received
is stored once. The command converts on one goroutine, so it uses at most
one core (0.2–0.8 measured; the gate bounds the CPU time at 5 ms per 50 KB
file, measured about 0.5 ms, 1.1 ms with the race detector), and at most
32 MiB of memory (measured +3–7 MiB over its start, up to 17 MiB on a
very fast disk); it needs free disk space for one batch, at most 256 MiB.

### Turning it off

`./archivum encryption disable` decrypts every file back to `.eml`, under the
same rules: writers stopped, resumable, and off only after a full pass.
Run it before going back to a version below 1.5.0, which cannot read
encrypted files. An encrypted file that cannot be decrypted (damaged, or
under a data key the keyring lacks) is moved to `orphans/<time>/` and
listed; its message then shows up as `missing` in `verify`. To recover one
once the keyring that opens it is back, move it to its place in `messages/`
(the path below `orphans/<time>/`) and run `./archivum encryption disable` again;
on an archive that is off, it first looks for encrypted files in
`messages/`.
Files left in `tmp/` are moved to `orphans/<time>/tmp/` and kept as they
are. The keyring and the key stay; keep them as long as backups made with
encryption on exist. While they stay, the dumps that `./archivum backup` writes
after `disable` (without encryption) restore only with
`./archivum restore-dump --plaintext`, and their `BACKUP-NOTE.txt` says so (see
[Restore](#restore)).

**Old plaintext.** After turning it on, earlier plaintext can survive in
free space of the disk, in older snapshots and in backups made before. For
a clean state, restore onto a new volume and destroy the old one (see
[Security](../reference/security.md#the-archive-key)).

### Where the key lives

`./archivum encryption keygen` writes the archive key to `keys/archive.key`. The
default keys directory (`ARCHIVE_KEY_DIR`, `./keys`) lies in the Compose
project directory, next to `./data` and on the same disk: it protects copies
and backups of `data/`, not snapshots or a theft of that disk. For real
separation, move `ARCHIVE_KEY_DIR` to another disk, or feed
`ARCHIVUM_ARCHIVE_KEY_FILE` from a secret store (see
[Configuration](../reference/configuration.md)).

### Changing keys

| Task | Command | Downtime |
|---|---|---|
| Add a recovery key | `./archivum encryption add-key` | none |
| Remove a key that is no longer needed | `./archivum encryption remove-key FINGERPRINT` | none |
| Replace the archive key (routine) | `./archivum encryption rotate-key --new-key-file /keys/archive-2.key` | a restart |
| The archive key file is lost | configure a recovery key, then `./archivum encryption rotate-key --new-key-file /keys/archive-2.key --replace FINGERPRINT` (below) | a restart |
| A key leaked | remove or replace it, then `./archivum encryption rekey` | as for `enable` |

`./archivum encryption status` lists the slots with their fingerprints. The
commands that change the keyring first reconcile `data/keys/keyring` with
its copy in the database, so they need the database, and a key added to a
keyring file restored from a backup keeps its slot. `add-key`, `remove-key`
and `rotate-key` may run while the web server and the worker run; they
refuse while `enable`, `disable` or `rekey` runs.

**rotate-key** writes a new archive key and replaces exactly one slot with
a slot for it, labelled `archive key`: by default the configured key's, or
the one named by `--replace FINGERPRINT`. Without `--replace` it refuses,
and changes nothing, when the configured key is not labelled
`archive key` (a recovery key is configured): it names the slots, and you
pass `--replace` to choose, also with the configured key's own fingerprint.
Only that slot goes; every other slot stays, and no message file is
touched. The command prints the slots that exist afterwards, and if no
recovery key remains, it says to add one with `./archivum encryption add-key`. Then set
`ARCHIVUM_ARCHIVE_KEY_FILE=/keys/archive-2.key` in `.env` and restart
(`docker compose up -d`); the replaced key no longer opens the keyring.

**The archive key file is lost.** A recovery key opens the keyring
instead:

1. Look up the lost key's fingerprint: `./archivum encryption status` lists the
   slots, the lost one labelled `archive key`.
2. Configure the recovery key: put it in `ARCHIVUM_ARCHIVE_KEY` in
   `.env` (and remove `ARCHIVUM_ARCHIVE_KEY_FILE`).
3. Run, with the lost key's fingerprint:
   `./archivum encryption rotate-key --new-key-file /keys/archive-2.key --replace FINGERPRINT`.
   Without `--replace` it refuses, since the configured key is a recovery
   key.
4. Set `ARCHIVUM_ARCHIVE_KEY_FILE=/keys/archive-2.key`, remove
   `ARCHIVUM_ARCHIVE_KEY` again, and restart.

The recovery key keeps its slot. If the lost key may have been stolen
rather than misplaced, run `./archivum encryption rekey` afterwards, as after a
leak (below).

**rotate-key alone does not help after a key leaked.** The old key,
together with any older copy of the keyring (every backup and every copy
of `data/` holds one), still opens the data keys of that time, and so every
file encrypted with them. After a leak of any key:

1. Remove the leaked key's slot: for a recovery key
   `./archivum encryption remove-key FINGERPRINT`; for the archive key
   `./archivum encryption rotate-key --new-key-file /keys/archive-2.key` (with
   `--replace FINGERPRINT` if the archive key is not the configured one),
   which removes the replaced key's slot, and set `.env` as above.
2. Stop everything that writes, as for `enable`
   (`docker compose stop web worker`), and run `./archivum encryption rekey`
   (see below for the recovery keys it keeps).
3. Start again: `docker compose up -d`.

`rekey` creates a new data key and a new keyring key, then re-encrypts
every message file under the new data key. Afterwards the leaked key opens
neither the keyring nor the new data key, whatever older copy of the
keyring it is used with. **Backups made before stay readable with the
leaked key**: they hold the keyring and the data keys of their time.
Replace them by new backups and destroy the old ones, and old snapshots,
where that matters.

**Which slots rekey keeps.** A new keyring key can only be wrapped for keys
at hand, so `rekey`:

- keeps the slot of the configured archive key;
- keeps the slot of each key you give with `--keep-key-file`;
- adds a new recovery key, unless `--no-recovery`;
- **drops every other slot, recovery keys included**, and lists each one.

The new recovery key is printed as soon as its slot is recorded, before the
first file is converted: write it down then, because the old recovery keys
no longer open the keyring from that moment. If the run is interrupted
before you saw it, the rerun lists the slots; add a recovery key with
`./archivum encryption add-key`. To keep an existing recovery key instead, write
it to a file in the keys directory that only the container user can read,
pass the file, and delete it afterwards:

```sh
sudo install -m 0400 -o 65532 -g 65532 /dev/stdin keys/recovery.key  # paste the key, then Ctrl-D
./archivum encryption rekey --keep-key-file /keys/recovery.key --no-recovery
sudo rm keys/recovery.key
```

`rekey` follows the rules of `enable`: writers stopped, the progress
printed, resumable by running it again, and done only after a full pass
from the start. Each file is decrypted and re-encrypted into `tmp/`,
synchronized, read back and checked against its SHA-256, and then replaces
the old file by an atomic `rename`; the directory is synchronized before
the position is recorded. The old data key stays in the keyring until a
full pass from the start finds no file naming it, so a crash at any point
leaves every message readable. A file that cannot be decrypted (damaged)
stays as it is and is listed, and its data key stays too; restore a good
copy from a backup, or delete the file once checked. The downtime is about
that of `enable` (table above): each file is read, decrypted, encrypted,
written and read back once, on one core, with at most 32 MiB of memory and
one batch of extra disk space.

**Old backups need the keys of their time.** A backup opens with the
archive key or a recovery key that had a slot when it was made, and with
the keyring it contains. Keep a replaced or removed key, offline, as long
as backups made before its removal exist.

**Restoring a dump from before a rekey** (`./archivum restore-dump`, see
[Encrypted backups](#encrypted-backups)) next to the data directory after
it keeps the newer keyring: its current data key and its slots win, so a
key whose slot the rekey dropped still opens nothing. The data keys are the
union of both copies, so the old data key that the rekey deleted comes back
into the keyring, which `restore-dump` reports as "merged both copies".
That is harmless: it is sealed under the new keyring key, and the dump with
its keyring copy holds it anyway. The next `rekey` deletes it again.

### Content encryption per account

An account's mail content can also be sealed in the database (content
encryption, switched per account; see
[Encryption](./accounts.md#encryption) and, for what it protects,
[Security](../reference/security.md#database-encryption-per-account)). Its
keys hang on encryption at rest:

- **Content keys.** The first switch on, or the first customer group with
  the encryption default on, creates the instance's content key, wrapped
  under the current data key of the keyring; it needs encryption at rest
  `on` and the archive key. A running web server or worker picks it up at
  once.
  Creating it seals all users' own tags and notes at once: about 10 seconds for
  50,000 messages with tags or notes, up to 3 minutes for 500,000. Meanwhile
  they cannot be changed; deletions, new changes for devices and sometimes new
  mail wait, and an attestation may give up; run it again afterwards. In a very
  large archive, make the first switch on the command line
  (`./archivum account encrypt`). A switch that waits for a lock goes on
  waiting, also after its page was closed, until it gets the lock or the
  server stops.
- **The archive key at the start.** While a content key exists, every
  command that reads or writes mail content opens the keyring and the
  content keys at its start and refuses without a key that opens them
  (exit code 4): `serve`, `worker`, `sync`, `import`, `fill`, `export`,
  `reindex`, `verify`, and also `hold add`, `retention preview`,
  `retention show`, `retention confirm`, `account purge` and `fill NAME`
  (`verify` starts without one, checks the attestations and stops with the
  reason). `backup` reads no content and needs no content key.
- **Rekey.** `./archivum encryption rekey` rewraps the content keys under the new
  data key, creates a new content key and queues a reseal of every
  encrypted account: the worker seals its rows again under the new key and
  retires the old key once no row names it. While a reseal runs, a
  conversation whose messages are under two keys shows as two threads in
  the list; opening a message shows the whole conversation. `rotate-key`,
  `add-key` and `remove-key` leave the content keys as they are.
- **Turning encryption at rest off.** `./archivum encryption disable` refuses
  while an account's content encryption is not off, while sealed content
  exists or while a customer group's encryption default is on: switch
  those accounts off (`./archivum account encrypt NAME off --yes`), wait until
  `./archivum status` shows no run, and set the defaults off
  (`./archivum group set-encryption NAME --default off`).
- **Backups and loss.** A dump holds the content keys wrapped under the
  data key of its time and opens with the keyring next to it, so
  `restore-dump` brings encrypted accounts back as they were. Without the
  archive key and every recovery key, the sealed content is lost, as the
  message files are.

**PostgreSQL's logging settings.** The worker and the web server pass the
plaintext of encrypted accounts to PostgreSQL as statement parameters
(while they seal, search and match legal holds). The bundled
`docker-compose.yml` starts PostgreSQL with `log_parameter_max_length=0`
and `log_parameter_max_length_on_error=0`. On another PostgreSQL server, set
the same two (in `postgresql.conf`, or
`ALTER SYSTEM SET log_parameter_max_length = 0;` and
`ALTER SYSTEM SET log_parameter_max_length_on_error = 0;`, then
`SELECT pg_reload_conf();`). `log_parameter_max_length_on_error` must be 0
in any case (its default): otherwise the log shows the parameters of every
failing statement. If you leave `log_parameter_max_length` as it is, leave
statement logging off: `log_statement` `none`, `log_min_duration_statement`
at -1, `log_min_duration_sample` at -1 or `log_statement_sample_rate` at 0,
and `log_transaction_sample_rate` at 0. A slow-query log
(`log_min_duration_statement` of 0 or more) otherwise writes the decrypted
text of search snippets and of the background work to the server log.
`./archivum status` warns while an account is encrypted or being switched and the
server would log parameters, and `./archivum account encrypt NAME on` warns when
it switches one on. Old log files keep what they hold until they are
deleted.

**Planner statistics.** PostgreSQL samples column values for its query
planner (`pg_statistic`): values up to about 1 KB of every content column
of `messages`, `attachment_texts` and `envelopes` (subjects, addresses,
Message-IDs, attachment names, short bodies and texts). After an account's background work has ended,
the samples of its old plaintext stay until the next `ANALYZE` of the
table; autovacuum runs it after the conversion's updates. To clear them at
once:

```sh
docker compose exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "VACUUM (ANALYZE) messages, attachment_texts, envelopes"'
```

`VACUUM` also marks the dead row versions with the old plaintext as free;
their bytes remain in the data files until they are reused. The app never
runs `VACUUM FULL`, which locks the tables and needs their size again on
disk.

### A clean volume

Old plaintext of an account switched on stays in PostgreSQL's data files,
WAL and earlier backups until their own retention ends; old plaintext of
message files after `encryption enable` stays in free space of the disk and
in older snapshots (see
[Security](../reference/security.md#what-stays-readable)). For a database
and a data directory without it:

1. Wait until the background work has ended: `./archivum status` shows no
   content encryption run.
2. Take a backup: `./archivum backup ./backups` (encrypted with encryption at
   rest on).
3. Stop the web server and the worker: `docker compose stop web worker`.
4. In `.env`, set `ARCHIVUM_PGDATA_VOLUME` to the name of a new
   volume and `ARCHIVE_DIR` to a directory on the new disk. The new
   volume must be on the new disk too (Docker's data root, or a volume
   driver or bind mount there): removing the old volume does not erase its
   blocks, so destroy the old disk or its encryption key (step 9). Copy
   `data/` (or the old `ARCHIVE_DIR`) into the new `ARCHIVE_DIR`; on Linux
   the files must belong to UID 65532: `sudo chown -R 65532:65532 <dir>`.
5. Start the new, empty database: `docker compose up -d postgres`.
6. Restore the dump: `./archivum restore-dump backups/<database>-<time>.dump.enc`.
   The new database is empty, so no `dropdb` is needed (see
   [Restore](#restore)).
7. Start the rest: `docker compose up -d`.
8. Check: `./archivum verify`, and `./archivum status` for the accounts' state. Keep
   the old volume and data directory until this passes.
9. Destroy the old disk or its encryption key (with the old volume and data
   directory on it), their snapshots, and the backups, WAL archives and
   PostgreSQL and application log files made before the switch, where that
   matters.

## Upgrades

Back up first (see [Backups](#backups)) and read the release notes of every
version you skip: they list database migrations and manual steps. Also check
`.env` for an `ARCHIVUM_IMAGE` line (or an old name of it; see below). If the
pull fails with `unauthorized` or `denied`, see
[Log in to ghcr.io](#log-in-to-ghcr-io). Then, in your installation directory
(the one with `.env` and `./archivum`, whatever its name), download the bundle
without an account:

```sh
curl -fsSLO https://github.com/pklnx/archivum/releases/latest/download/archivum.tar.gz
curl -fsSLO https://github.com/pklnx/archivum/releases/latest/download/SHA256SUMS
```

or, with [GitHub CLI](https://cli.github.com/) (any GitHub login, `gh auth login`
once):

```sh
gh release download --repo pklnx/archivum --pattern archivum.tar.gz --pattern SHA256SUMS --clobber
```

Then check and extract it, and upgrade:

```sh
sha256sum -c --ignore-missing SHA256SUMS   # macOS: shasum -a 256 -c --ignore-missing SHA256SUMS
tar -xzf archivum.tar.gz --strip-components=1
./archivum migrate              # apply new database migrations with the new image
docker compose up -d web  # restart the web server with the new image
./archivum --version            # the version you are running
```

With the bundled `docker-compose.yml`, the web server and the worker also
apply pending migrations themselves when they start
(`ARCHIVUM_MIGRATE_ON_START=on`, see
[Start-up migrations](#start-up-migrations)), so `docker compose up -d web`
alone upgrades the database too. `./archivum migrate` first shows the migrations
and their messages in the terminal and finds a problem before the web
server is down; both use the same lock.

With the [worker service](#background-jobs) on (`COMPOSE_PROFILES=worker`),
restart it too: `docker compose up -d web worker` instead of
`docker compose up -d web`, here and in the steps below.

With the SMTP server's certificate mounted by `docker-compose.smtp.yml`
([SMTP certificate](#smtp-certificate)), every `docker compose` command for
the web server needs that file too: set
`COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml` in `.env` once, or
add `-f docker-compose.yml -f docker-compose.smtp.yml` to each command here.

`docker compose up -d web`, `docker compose stop` and `docker compose restart`
give the web server up to 45 seconds to shut down. It ends syncs and fills
right away and records how far they got, so they resume at the next run.
Open HTTP requests get 10 seconds and SMTP connections (journaling) 30
seconds; mail still in transfer is stored or, if it is cut off, retried by
the sending mail server. Compose commands that recreate or restart `postgres`
together with `web` (`docker compose up -d`, `docker compose restart postgres`)
restart `web` too, so its start-up checks run again; `./archivum`
starts only `postgres`.

`--strip-components=1` extracts the bundle's files into the current
directory instead of an `archivum/` directory below it, so the steps
work whatever your installation directory is called. The new bundle
replaces `docker-compose.yml`, `docker-compose.smtp.yml`, `./archivum`, `./ka`, `./ma`,
`.env.example`, `README.txt`, `LICENSE` and `NOTICE` and keeps `.env` and `data/`. Compare
`.env.example` with your `.env` for new settings, but leave out its
`COMPOSE_PROJECT_NAME` and `ARCHIVUM_DB_NAME` lines: they are the
names of a new installation, and an existing one keeps its own (see
[Rename the Compose project](#rename-the-compose-project)). `--clobber`
replaces the files of the previous download. `SHA256SUMS` lists all three bundles of the release, hence
`--ignore-missing`. A specific version instead of the latest: put its tag
first, for example
`gh release download v1.7.2 --repo pklnx/archivum --pattern archivum.tar.gz --pattern SHA256SUMS --clobber`
(with `curl`, the URL has `releases/download/v1.7.2/` instead of
`releases/latest/download/`). Releases up to 1.7.1 are not on the releases
page of this repository, which starts with 1.7.2; their images stay on
ghcr.io.

Until 2.0 every release also has `keepia-archive.tar.gz` and
`mail-archive.tar.gz`, the same files in a `keepia-archive/` and a
`mail-archive/` directory, so the steps of 1.7 to 1.10 and of 1.6 and
earlier keep working. `./ka` and `./ma`, the old names of `./archivum`, run
`./archivum` and note the new name on stderr (in a cron mail too); the old
Compose service names (`keepia-archive`, `keepia-archive-keygen`,
`keepia-archive-keys`, `mail-archive`, `mail-archive-keygen`,
`mail-archive-keys`) and the binary's old names `keepia-archive` and
`mail-archive` in the image work the same. An override file such as
`docker-compose.override.yml` that sets options under the old keys needs
the new keys `archivum:`, `archivum-keygen:` and `archivum-keys:` (see
[Upgrading from keepia Archive](#upgrading-from-keepia-archive)).
`./archivum` runs the new services, so settings under the old keys are
ignored. The old service names do not get settings under the new keys
either: in your own scripts, call `./archivum` or the new service names.

An `ARCHIVUM_IMAGE` line (or `KEEPIA_ARCHIVE_IMAGE`, `MAIL_ARCHIVE_IMAGE`)
in the kept `.env` (see [Versions](#versions))
overrides the new bundle's image: the web server and the CLI (`./archivum`) go on
using the image it names, and `./archivum --version` shows that image's version.
Check it before `./archivum migrate`:

- Keep the line if it names a newer build of your own than the new release.
- Otherwise, if it names an `X.Y` tag of `ghcr.io/pklnx/archivum`, set it to the
  new release's `X.Y` tag, for example `ghcr.io/pklnx/archivum:1.12`, and
  run `docker compose pull web` (it restarts nothing; migrate before starting
  web): a tag that is already on the machine is not pulled again.
- In any other case, remove the line or set it to the new release's exact
  image, for example `ghcr.io/pklnx/archivum:X.Y.Z`. An image of 1.10 or
  older (`ghcr.io/keepia/archive`, `ghcr.io/pklnx/mail-archive`) does not
  start with the new `docker-compose.yml`, and `./archivum` refuses it; see
  [Upgrading from keepia Archive](#upgrading-from-keepia-archive).

If you ran the steps above with the line in place, change it as described
and repeat the upgrade from `./archivum migrate` on, with the manual steps from
the release notes and the [One-time steps](#one-time-steps) in their order,
then run `docker compose up -d web`.

`./archivum restore-dump` needs the image of the same release as `./archivum`: `./archivum`
passes the holder in the image what it read about the dump (since 1.5.2).
An older `./archivum` with a newer image is refused with "./archivum is older than the
image"; a newer `./archivum` with an older image (for example a kept
`ARCHIVUM_IMAGE` line) fails with "unknown flag: --dump-name". Both
stop before anything is restored; fix the `ARCHIVUM_IMAGE` line as
above.

With a clone of the repository (see [From source](./getting-started.md#install)),
`git pull` replaces the download, and `./archivum migrate` rebuilds the image for
every service, so the web server and a cron job that uses `docker compose
run` both run the new version afterwards.

Two `./archivum migrate` runs at the same time wait for each other, and after a
killed `migrate` the next one may wait for the database server to end the
killed statement; see [`migrate`](../reference/cli.md#migrate) for the messages
and time limits.

When upgrading from a version before 1.16.1, PostgreSQL can still be busy with
a mail whose text takes very long to index. That does not stop with the web
server, and a migration or the next sync of that mail would wait for it. So
check **before** the upgrade: run `docker compose stop web worker`, make sure
no other `./archivum` command runs, and look at `docker compose stats
postgres`. If it still shows about 100 % CPU after a few minutes, run `docker
compose restart --no-deps postgres` once. Do not restart it while `./archivum
migrate` runs: a migration itself can keep PostgreSQL busy. No mail is lost:
the next sync, or the sending server's retry, brings the mail again.

Before 1.16.1, a mail with an extremely large number of different words failed
with `string is too long for tsvector` or `db 54000`. After the upgrade there
is nothing to run: the next sync of the folder goes on where it stopped, and
at their start the web server and the worker queue the background jobs that
failed this way again, including switching content encryption on. Start a
one-time fill or an import that failed this way again yourself.

<a id="log-in-to-ghcr-io"></a>

### Log in to ghcr.io

The images of 1.11 and newer, `ghcr.io/pklnx/archivum`, are public: Docker
pulls them without a login to ghcr.io.

A saved login can still get in the way. Docker sends it with every pull from
ghcr.io, so when its token has expired or was revoked, even a pull of the
public image fails with `unauthorized` or `denied`. Remove it, as the user
who runs `./archivum` and `docker compose` (with `sudo`, as root):

```sh
docker logout ghcr.io
```

The images of 1.10 and older, `ghcr.io/keepia/archive` and
`ghcr.io/pklnx/mail-archive`, stay private. Only to pull one of them, for
example for a rollback, log in once on the machine, as the same user, with a
GitHub account that may read them:

1. On GitHub, create a personal access token (classic) with only the scope
   `read:packages` and an expiry date (Settings, Developer settings,
   Personal access tokens, Tokens (classic)). GitHub Packages does not
   accept fine-grained tokens.
2. Log in; Docker asks for the token as the password:

   ```sh
   docker login ghcr.io -u <github-user>
   ```

Docker keeps the login in that user's `~/.docker/config.json`, or in a
credential helper if one is configured, not in the installation
directory. Never put the token into `.env`, `docker-compose.yml` or any
other file of the bundle or of the repository: they are copied, compared and
backed up. When you no longer need the old images, remove the login with
`docker logout ghcr.io`, so that it cannot block a pull once its token
expires. With a clone of the
repository (see [From source](./getting-started.md#install)), `./archivum` builds the
image locally and needs no login to ghcr.io; the build itself needs a
packages token (`NODE_AUTH_TOKEN`, a classic token with `read:packages`) for
the web UI's design system package.

<a id="renamed-variables-1-7-0"></a>

### Renamed variables (1.7.0 and 1.11.0)

Since 1.11.0 every variable starts with `ARCHIVUM_`. From 1.7.0 to 1.10 it
started with `KEEPIA_ARCHIVE_`, until 1.6 with `MAIL_ARCHIVE_`; the rest of
the name is the same, for example `KEEPIA_ARCHIVE_SECRET_KEY` and
`MAIL_ARCHIVE_SECRET_KEY` are now `ARCHIVUM_SECRET_KEY`. An upgrade needs no
change: the old names keep working in every 1.x release and will be removed
in a later major release. The rules are in
[Configuration](../reference/configuration.md#old-variable-names).

- While an old name is set, the web server, the worker and every `./archivum`
  command log one warning at start, on stderr, that names the old variables
  and their new names, never their values. A cron job such as `./archivum sync`
  therefore mails it on every run until you rename them. At
  `ARCHIVUM_LOG_LEVEL=error` it is not shown.
- To rename, replace `KEEPIA_ARCHIVE_` and `MAIL_ARCHIVE_` with `ARCHIVUM_`
  in `.env` (and in any script, unit file or secret store that sets them),
  then run `docker compose up -d web` (`web worker` with the worker on):
  `sed -i.bak -e 's/^KEEPIA_ARCHIVE_/ARCHIVUM_/' -e 's/^MAIL_ARCHIVE_/ARCHIVUM_/' .env`
  (then delete `.env.bak`: it holds the same secrets).
- Do not keep two names of a variable with different values: the web
  server, the worker and every command then refuse to start (exit code `4`)
  and name both variables. The same value under several names only gives
  the warning.
- With Docker Compose, set a variable for a single run
  (`docker compose run -e …`) or in a `docker-compose.override.yml` only
  under its new name: Compose already passes the new name with the value
  from `.env` (or the default), so an old name set there differs from it and
  the command refuses to start. Names in `.env` or in the shell are not
  affected.
- `KEEPIA_ARCHIVE_IMAGE`, `KEEPIA_ARCHIVE_VERSION`, `MAIL_ARCHIVE_IMAGE` and
  `MAIL_ARCHIVE_VERSION`, which only Docker Compose and `./archivum` read,
  work the same way as `ARCHIVUM_IMAGE` and `ARCHIVUM_VERSION`; the newest
  name that is set wins. So do the names Compose alone reads:
  `KEEPIA_ARCHIVE_DB_NAME` and `KEEPIA_ARCHIVE_PGDATA_VOLUME` (now
  `ARCHIVUM_DB_NAME` and `ARCHIVUM_PGDATA_VOLUME`).

<a id="upgrading-from-keepia-archive"></a>

### Upgrading from keepia Archive

Up to 1.10 the product was called keepia Archive, the wrapper `./ka`, the
image `ghcr.io/keepia/archive` and the bundle `keepia-archive.tar.gz`. An
installation of 1.7 to 1.10 upgrades as in [Upgrades](#upgrades) and keeps
running unchanged: its `.env` keeps `COMPOSE_PROJECT_NAME=keepia-archive`
and `KEEPIA_ARCHIVE_DB_NAME=keepia_archive`, so the project, the volume
`keepia-archive_pgdata`, the database and the backup names
(`keepia_archive-<time>.dump`) stay; the `KEEPIA_ARCHIVE_*` variables work
with a warning ([Renamed variables](#renamed-variables-1-7-0)); `./ka`, the
Compose services `keepia-archive`, `keepia-archive-keygen` and
`keepia-archive-keys`, the binary's name `keepia-archive` in the image and
the bundle `keepia-archive.tar.gz` keep working until 2.0 (`./ka` notes its
new name on stderr). Three things need a change, before `./archivum migrate`:

- **An override file needs the new keys.** A `docker-compose.override.yml`
  that sets options under `keepia-archive:`, `keepia-archive-keygen:` or
  `keepia-archive-keys:` (or under the `mail-archive` keys of 1.6) must
  name them `archivum:`, `archivum-keygen:` and `archivum-keys:`. The old
  service names are aliases of the new services, and `./archivum` runs the
  new ones, so settings under the old keys are ignored:
  `sed -i.bak -e 's/^  \(keepia\|mail\)-archive\(-keygen\|-keys\)\{0,1\}:/  archivum\2:/' docker-compose.override.yml`
  (GNU sed; check the result).
- **Variables in an override file need the new names.** A variable that a
  `docker-compose.override.yml` sets under its old name
  (`KEEPIA_ARCHIVE_REQUIRE_2FA: "true"` under `environment:`, or a
  `MAIL_ARCHIVE_` name of 1.6) meets the same variable under its new name,
  which `docker-compose.yml` now passes with the value from `.env` or its
  default. The two values differ, so the service it is set for (the web
  server, the worker or a command) refuses to start (exit code `4`) and
  says to remove the old name. Rename it
  instead of removing it, or the setting falls back to its default:
  `sed -i.bak -e 's/^\( *\)\(KEEPIA_ARCHIVE_\|MAIL_ARCHIVE_\)/\1ARCHIVUM_/' docker-compose.override.yml`
  (GNU sed; check the result). Variables in `.env` keep working under
  their old names.
- **An image of 1.10 or older does not start.** A line
  `KEEPIA_ARCHIVE_IMAGE=ghcr.io/keepia/archive:…` (or `ARCHIVUM_IMAGE` or
  `MAIL_ARCHIVE_IMAGE` naming `ghcr.io/keepia/archive` up to 1.10, also
  as `1`, `latest` or without a tag, or `ghcr.io/pklnx/mail-archive`), or
  an `image:` in an override file, would
  run the old binary with the new `docker-compose.yml`. That binary does not
  read the `ARCHIVUM_*` variables, and `docker-compose.yml` passes the
  database URL only as `ARCHIVUM_DATABASE_URL`, so the old binary finds no
  database and does not start. `./archivum` refuses such an image before it
  runs anything and names the line; remove it to use the release's image,
  or point it at `ghcr.io/pklnx/archivum`. A `docker compose` command run
  directly is not checked.

What changes on the outside, for monitoring and for users:

- **Metrics** are named `archivum_…`; the `keepia_archive_…` and
  `mail_archive_…` names are still written until 2.0
  ([Metrics](#metrics)).
- **Webhooks** carry the header `X-Archivum-Id`, and still
  `X-Keepia-Archive-Id` and `X-Mail-Archive-Id`; the `User-Agent` is
  `archivum keepia-archive mail-archive`, so filters on either old token
  keep matching ([Webhook alerts](#webhook-alerts)). Titles start with
  `archivum:` instead of `keepia Archive:`.
- **Alert mails** have the subject prefix `archivum:` instead of
  `keepia Archive:`: adjust mail filters that match it
  ([Email alerts](#email-alerts)).
- **Authenticator apps and passkeys** that users set up before keep their
  old label (`keepia Archive`) and keep working; new ones are labelled
  `archivum`. Nothing to do.
- **API keys:** the realm of the `WWW-Authenticate` header is `archivum`.
- **Exchange objects** (journal rule, connector, mail contact) that the
  [journaling guide](./journaling.md) or the web UI had you create before 1.11
  are named `keepia Archive`; they keep that name and keep working, and new
  ones are named `archivum`. Commands that address an old object take
  `-Identity "keepia Archive"`.
- **The image** comes from `ghcr.io/pklnx/archivum`, which is public: it
  needs no login to ghcr.io. A `docker login ghcr.io` made for
  `ghcr.io/keepia/archive` is only needed to pull its old tags; if its token
  has expired, `./archivum migrate` stops with `unauthorized` or `denied`
  before it changes anything: run `docker logout ghcr.io` (see
  [Log in to ghcr.io](#log-in-to-ghcr-io)). `ghcr.io/keepia/archive` keeps
  the images of 1.10 and older, but gets no newer release.
- **`./ka` and `./ma` print a note on stderr on every call**, so a cron job
  that ran them silently mails that note on every run until its script
  calls `./archivum`.

Optional renames, each on its own: the variables (above), the project and
volume ([Rename the Compose project](#rename-the-compose-project)),
`./ka` to `./archivum` in scripts and cron jobs, and the old service names
to the new ones.

### Rename the Compose project

An installation keeps the names it was set up with, across upgrades and
without any change. One from before 1.7 has the Compose project
`mail-archive` (containers such as `mail-archive-web-1`, the network
`mail-archive_default`), the database volume `mail-archive_pgdata`, the
database and its role `mailarchive`, and the backup names
`mailarchive-<time>.dump`: its `.env` has no `COMPOSE_PROJECT_NAME`, so
`docker-compose.yml` falls back to the project `mail-archive`, and the
volume is named after the project. One of 1.7 to 1.10 has `keepia-archive`,
`keepia-archive_pgdata` and `keepia_archive` from the two lines its
`.env.example` gave it (`COMPOSE_PROJECT_NAME=keepia-archive`,
`KEEPIA_ARCHIVE_DB_NAME=keepia_archive`). A new installation gets
`archivum`, `archivum_pgdata` and `archivum` from the two lines at the top
of today's `.env.example`.

Renaming the project of an existing installation is optional and changes
only the names of its containers and its network:

1. Stop it; the volume stays:
   ```sh
   docker compose down
   ```
2. Set the project in `.env` and add the volume line, so that the renamed
   project keeps the old volume (Docker cannot rename volumes). From before
   1.7:
   ```sh
   COMPOSE_PROJECT_NAME=archivum
   ARCHIVUM_PGDATA_VOLUME=mail-archive_pgdata
   ```
   From 1.7 to 1.10, replacing its `COMPOSE_PROJECT_NAME` line and keeping
   its database line (`KEEPIA_ARCHIVE_DB_NAME=keepia_archive`, or the same
   under `ARCHIVUM_DB_NAME`):
   ```sh
   COMPOSE_PROJECT_NAME=archivum
   ARCHIVUM_PGDATA_VOLUME=keepia-archive_pgdata
   ```
3. Start it again: `docker compose up -d web` (`web worker` with the
   worker on), and check with `./archivum status` that the messages are there.

From then on Compose warns on every command that the volume "already exists
but was created for project mail-archive" (or keepia-archive); that is
expected, and the volume is the right one. The database keeps its name:
renaming a PostgreSQL database needs it free of all connections and a new
database URL, and gains nothing. So do not add `ARCHIVUM_DB_NAME=archivum`,
and do not remove an existing database line.

Never change `COMPOSE_PROJECT_NAME` alone, and never rename the project while
the old one runs: Compose would create a new, empty database volume next to
the old one. Two checks stop that before anything is written to it:

- `./archivum` refuses to run while containers of another Compose project run
  from the installation directory, and names both projects.
- `serve`, `worker` and `migrate` refuse (exit code `4`) an empty database
  while the data directory holds messages: "this is not the database of
  this archive".

Then undo the change in `.env` (or add the `ARCHIVUM_PGDATA_VOLUME`
line), stop the wrong stack with `docker compose -p <wrong name> down`, and
start the right one again. Once `./archivum status` shows the messages again,
the empty volume can go: `docker volume rm <wrong name>_pgdata`, by its
name, never `down -v`, which removes the volume of the project `.env`
names. `restore-dump` is not refused: it is the way to load a backup into
an empty database ([Restore](#restore)). To start a new, empty archive in
the same data directory instead, move its `messages/` directory aside
first.

The same applies to `docker compose -p NAME`: it names the project, and
with it the volume.

### Start-up migrations

`serve` and `worker` take the migration lock of `./archivum migrate` when they
start, and hold it until they have checked the database schema:

- First, an empty database (no migration applied) while the data directory
  holds messages is refused with exit code `4`, as by `./archivum migrate`: it is
  not the database of this archive, most likely after a renamed Compose
  project or volume; see
  [Rename the Compose project](#rename-the-compose-project). A new
  installation, an empty data directory or one with only a keyring (from
  `./archivum encryption keygen` before the first start) passes.
- With `ARCHIVUM_MIGRATE_ON_START=on` (the default in the bundled
  `docker-compose.yml`), they first do what `./archivum migrate` does: the
  one-time index rebuild of a database from the `postgres:18-alpine` image,
  the pending migrations and the password upgrade. The log names the pending
  migrations and each one applied.
- Then they check the schema. With migrations still pending (start-up
  migrations `off`, the default of the binary outside Compose), they refuse
  to start: `the database schema is not up to date: 1 migration
  (00039_instance_state.sql) pending; run ./archivum migrate, or set
  ARCHIVUM_MIGRATE_ON_START=on`. A database that a newer version
  migrated is refused too, with both versions; see
  [Going back after an upgrade](#going-back-after-an-upgrade).
- On a new instance (no user, no message, no state of encryption at rest
  yet), the first of them to get the lock turns encryption at rest on with
  the archive key, or refuses to start without one (exit code `4`); see
  [Encryption at rest](#turning-it-on). It refuses too, naming it, while a
  command-line writer such as `./archivum import` runs.
- The web server then checks the secret key against the check value the
  database keeps, and refuses another key; see
  [The secret key](../reference/security.md#the-secret-key). The worker does
  not need the key.
- Last, while no user exists, the web server stores the hash of the
  configured setup token, or revokes a stored one when none is configured;
  see [Start from configuration](./getting-started.md#start-from-configuration).

While it starts, the web server already listens: `/healthz` answers `503`
with `{"status":"starting"}` and every other request `503` with
`Retry-After: 5`, so a monitor tells a start that waits or migrates from a
server that is down. Once the start is complete the same listener serves
the web UI and `/healthz` answers `ok`.

The other commands that use the database (`./archivum user add`, `./archivum sync`,
...) refuse in the same way while migrations are pending or the database is
newer; `./archivum backup` and `./archivum status` only warn, so the backup before an
upgrade works. `./archivum status` ends with a `schema:` line.

**Several starts at the same time.** The web server, the worker and
`./archivum migrate` started together wait for each other: the first applies the
migrations, the others then find nothing left to do. Each migration is
applied once. A process that waits logs `waiting for the migration lock`
(or prints `another migrate is running`); the wait has no time limit,
because a first migration may rebuild indexes for many minutes. Processes
of the older version that still run are not stopped by this: Compose stops
them when it recreates the containers, so update web and worker together.

**Backups.** A start does not take a backup: the image has no `pg_dump`.
Take one before every upgrade (`./archivum backup`, or a snapshot of the volumes),
also when an image update starts the migration. Before it migrates an
existing database, the start logs the time of the last `./archivum backup` from
the audit log, and a warning when there is none from the last 26 hours.
The warning does not stop the start: a snapshot leaves no audit entry.

**Exit codes.** `serve` and `worker` end with exit code `3` when a
migration failed (see below) and `4` when a start-up check refused, such as
pending migrations without start-up migrations, a database that is newer
than the binary, or, for `serve`, a missing, unprotected or wrong secret
key. Other errors end with `1`. Commands that use the database
refuse with `4` as well, and `./archivum migrate` ends with `3` when a migration
failed. Under Compose, `restart: unless-stopped` starts the container again
after either code; the log shows why.

#### When a migration fails

Each migration runs in a transaction of its own. When one fails, it is
rolled back completely; the migrations before it in the same run stay
applied. The process logs an `ERROR` line and ends with exit code `3` and a
message that names the failed migration, the error, and the migrations this
run kept:

```
error: migration 00041_example.sql failed and was rolled back: ERROR: ... (SQLSTATE 23505)
applied in this run and kept: 1 migration (00040_other.sql)
starts do not run it again while the file is unchanged; ./archivum migrate does
restore the backup from before the upgrade, or fix the cause and start again (docs/guide/operations.md, "When a migration fails")
```

An error that comes back on the same data (invalid data, a constraint, a
syntax or permission error, a check the migration raises itself) is
recorded in the database with the migration's number and a hash of its
file. The next start with the same migration refuses at once with exit
code `3`, without running it again, so a restart loop does not repeat a
long failing statement every minute. An error that may pass (a lock or
statement timeout, a lost connection, a full disk, a cancelled start) is
not recorded: the next start runs the migration again. A migration that
fails before the upgrade to 1.6.0 created the record's table is only
logged.

Then either:

- restore the backup from before the upgrade (see [Restore](#restore)) and
  start the old version again, or
- fix the cause, for example the data a constraint refuses, and run
  `./archivum migrate`. It runs the migration again also when it is recorded,
  and clears the record when it succeeds. A new image whose migration file
  differs is run again at start as well.

A failed one-time index rebuild (databases from the `postgres:18-alpine`
image of versions before 1.0.0, see [Database locale](#database-locale)) is
not recorded and runs again at every start.

#### Going back after an upgrade

From 1.6.0 on, an older version refuses a database that a newer one
migrated: `the database schema is at migration 40, newer than this
binary`. Versions before 1.6.0 do not check and start anyway, on a schema
they do not know; going back to one needs the restore all the same. To go
back:

1. Stop the web server and the worker: `docker compose stop web worker`.
2. Restore the backup from before the upgrade (see [Restore](#restore)).
3. Start the old image: set `ARCHIVUM_IMAGE` in `.env` to it (see
   [Versions](#versions)) and run `docker compose up -d web`.

Mail archived since the upgrade is not in that backup; the message files
stay in `data/` and `./archivum verify` lists them as orphans. Rolling back with
`./archivum migrate down` instead deletes the data of each migration it undoes
and is meant for development.

### Versions

Versions follow [semantic versioning](https://semver.org/), `X.Y.Z`, from
`1.0.0` on:

- a **major** release (`2.0.0`) has a breaking change that needs manual steps
  when upgrading (see the release notes);
- a **minor** release (`1.5.0`) adds features and may change the database
  schema; then it needs `./archivum migrate`, or a start with
  [start-up migrations](#start-up-migrations) on;
- a **patch** release (`1.4.3`) normally has fixes only, without a migration
  or a breaking change.

Licence: versions up to and including 1.7.1 were released under the MIT
License, and whoever received them under it keeps those rights. Versions
after 1.7.1 are licensed under the PolyForm Strict License 1.0.0; the
bundle carries `LICENSE` and `NOTICE`.

The maintainer can release with a lower version than the labels propose, so
read the release notes: they list database migrations and breaking changes
under their own headings.

Releases are tagged `v1.0.0` in the repository. Each release publishes
`ghcr.io/pklnx/archivum` for `linux/amd64` and `linux/arm64` with four
tags:

| Tag | Points to | Brings |
|---|---|---|
| `1.4.2` | Exactly this build. The bundle's `docker-compose.yml` uses it. | Nothing new. |
| `1.4` | The newest `1.4.x` release. | Patch updates: normally no migration and no breaking change. |
| `1` | The newest `1.x.y` release. | Features, and migrations when there are any, so run `./archivum migrate` after each update; normally no breaking change. |
| `latest` | The newest release. | Everything, breaking changes included. |

Set `ARCHIVUM_IMAGE` in `.env` to use another tag or your own build.
Pinning an exact version is safer than `latest`. **Do not update images
automatically** (Watchtower, Renovate, Diun, or a floating tag such as
`latest` or a major tag like `1`): with
[start-up migrations](#start-up-migrations) on, as in the bundled
`docker-compose.yml`, the web server migrates the database at its next
start, without the backup an upgrade needs before it; with them off, it
refuses to start until `./archivum migrate` runs. A tool on `latest` also installs
breaking changes without their upgrade steps. If a tool updates the image anyway, pin an exact
version or an `X.Y` tag such as `1.4`, which gets patch releases only. The
images carry a provenance attestation and an SBOM.

The tags and images of releases before 1.0.0 stay available. Releases up to
1.6.3 were published as `ghcr.io/pklnx/mail-archive`, 1.7.0 to 1.10 as
`ghcr.io/keepia/archive`; their tags stay there, but those images get no
newer releases and do not start with the `docker-compose.yml` of 1.11 or
later, so remove an `ARCHIVUM_IMAGE`, `KEEPIA_ARCHIVE_IMAGE` or
`MAIL_ARCHIVE_IMAGE` line in `.env` that names one (see
[Upgrading from keepia Archive](#upgrading-from-keepia-archive)).

Pull requests that change the database schema carry the label
`db-migration`. Back up the database before you upgrade past one of them.

`./archivum migrate status` lists applied and pending migrations.

### One-time steps

Upgrading from a version before 1.0.0: the one-time steps of those versions
are in the table [Before 1.0.0](#before-1-0-0) below. The
[releases page](https://github.com/pklnx/archivum/releases) starts with 1.7.2
(see [Upgrades](#upgrades)), so the release notes of older versions are not
there.

| When upgrading from | Run |
|---|---|
| A version without deletion records by account and group | Nothing to run. The migration adds a table with the deletion records by account and customer group, fills it from the existing records and adds triggers that keep it. Until it is done, retention runs and purges wait; syncs, deliveries, searches and reads go on. If a retention run or purge is deleting at that moment, syncs and deliveries wait with it. Measured with 1.2 million deleted messages on PostgreSQL 18 with 2 cores, 3 GB and `shared_buffers` of 768 MB (the default is 128 MB), the records in memory: about 4 seconds, 16 seconds with the disk busy with other work. It needs free disk space: about 230 bytes for each account and each group a message was deleted from (505 MB for the 2.2 million rows measured), and while it runs about as much again for the write-ahead log and half of that for temporary files. Rolling it back (`./archivum migrate down`, for development) loses nothing: the next upgrade fills the table again. |
| A version without tags and notes | Nothing to run. The migration adds a table and reads the change log for offline copies once; syncs, deliveries and deletions wait until it is done: about 3 seconds with 3.2 million log entries on PostgreSQL 18 with 2 cores. Going back means restoring the backup from before the upgrade; tags and notes made since then are lost. |
| A version that connects to internal IMAP servers (before 1.16.1) | Before the update, if you archive from a mail server with an internal address (own network, NAS, Proton Bridge, Tailscale `100.x`): add its address to `.env`, otherwise its syncs fail from the update on: `ARCHIVUM_IMAP_ALLOWED_NETWORKS=192.168.1.20`. A single address is written as `192.168.1.20`; a range in CIDR form, as `192.168.1.0/24` (not `192.168.1.1-192.168.1.50`, which stops the start). Several entries are separated by commas; host names are not accepted. `./archivum account list` shows each account's server (not the source of a recurring fill). Nothing is lost if you forget it: the account's error names the address; add it, run `docker compose up -d web`, and the next sync fetches what waited. A one-time fill that was running during the update ends as failed and needs **Resume import** with the password. |
| A version that takes `ARCHIVUM_REQUIRE_2FA=on` for off (before 1.16.1) | Before the update, check two settings; the web server does not start with a wrong one. `ARCHIVUM_REQUIRE_2FA`: only `true` switched it on until now; `on`, `1` and `yes` now do too, so users without 2FA must set it up before they can go on, and an unknown value stops the start. Key directories (`ARCHIVE_KEY_DIR`, `SECRET_KEY_DIR`) must lie outside the data directory (`ARCHIVE_DIR`): one up to four levels down inside it now stops the start too. |
| A version in which a legal hold with a search filter kept only what search found (before 1.16.1) | Nothing to run; there is no migration. Holds that are active now follow the new rule at once, so a hold with only a search filter stops all deletion in the archive until it is released. To keep less, first add a hold by account and period, then release the old one; `./archivum hold list` shows them. See [Legal holds](./retention.md#legal-holds). |
| A version that does not count failing folders (before 1.16.1) | Nothing to run; there is no migration. An IMAP account in which a folder fails in every sync now counts as failing, so an alert may come for one that has been failing for some time: after three syncs (`ARCHIVUM_ALERT_AFTER_FAILURES`), once. The account's page shows the error. If you do not need the folder, exclude it. See [Alerts](./syncing.md#alerts). |
| A version without the change log for offline copies (before 1.15.0) | Stop the web server and the worker first: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). A deletion that still runs locks the mail tables in another order, and it and the migration could stop each other. The migration adds a log of the changes to locations, texts and envelopes, kept for 70 days, from which devices with an offline copy will read; triggers on the mail tables write it. It locks messages, their locations, attachment texts and envelopes, customer groups and devices against reading and writing, but rewrites, scans and indexes none of them, so its duration does not depend on the size of the archive; it needs no free disk space. Measured with 100,000 messages on PostgreSQL 18 with 2 cores and 4 GB: under 0.1 seconds. Rolling it back (`./archivum migrate down`, for development) deletes the log. |
| A version without access by address (before 1.14.0) | Nothing to run beyond the steps of the row below; the same `./archivum migrate` applies it. The migration adds the table of [access by address](./users.md#access-by-address) and triggers on the users and accounts tables, which end entries when a user or an account moves to another customer group. It rewrites no table; creating the triggers locks users and accounts against changes for a moment. Rolling it back (`./archivum migrate down`, for development) deletes every entry. |
| A version without envelope address keys (before 1.14.0) | Stop the web server and the worker before upgrading: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). A web server or worker of the old version that still runs after the migration fails every journal delivery (the SMTP server answers 451, and the sending server retries) until it is replaced. The migration adds a column for the address keys of each envelope (the addresses of its sender and recipients in lower case; for an account with content encryption, keyed tags of them), without rewriting the table, adds two checks that every envelope written from then on carries them (existing envelopes are not checked), and builds an index of them (one pass over the envelopes, which indexes none yet). Until it is done it holds an exclusive lock on the envelopes: journal deliveries, the message view of smtp accounts and the owner's `to:` filter wait. Measured on PostgreSQL 18 in Docker on a 10-core Apple M4 host with 1,000,000 envelopes (422 MB; every thousandth an Exchange journal report with 10,000 recipients): 0.05 seconds with the rows in memory; from disk it takes as long as reading the envelopes. Afterwards the web server, or the worker service if you run it, fills in the keys of the older envelopes in the background (see [Background jobs](#background-jobs)); `./archivum status` shows `address keys: N envelopes left` until it is done. On the same host that took 6.6 minutes for the 1,000,000 envelopes (about 2,500 per second), wrote about 6 GB of WAL (the next backups and a WAL archive grow by it) and added about 300 MB on disk for the keys and their index. With content encryption the content keys must be open, as for any journal delivery; until they are, the job waits and retries. Rolling the migration back (`./archivum migrate down`, for development) removes the keys and the job. |
| A version without Office attachment search (before 1.13.0) | Nothing to run; there is no migration. Afterwards the web server, or the worker service if you run it, extracts the text of Word, Excel, PowerPoint and OpenDocument attachments of older messages in the background, newest first, and logs at start how many messages are pending; `./archivum status` shows `attachment text: N message copies pending, extracted in the background` until it is done. It reads each stored message with attachments once more, but only its Office files: PDFs, other attachments and the text recognised from scans stay as they are and are not read or recognised again. About 7 ms per message without an Office file and 3 ms per Office file (measured on a 10-core Apple M4 host with PostgreSQL 18 in Docker, one job at a time); 100,000 messages with attachments take about 24 minutes of one core. `./archivum reindex` does the same at once in the foreground; it can run while the web server and syncs run, and can be interrupted and run again. Until a message is done it is found by its other text as before. Messages whose attachment text failed before (counted as failed `attachment_text` jobs by `./archivum jobs`) are left as they are; `./archivum jobs retry attachment_text` extracts them again, Office files included. If an older version still runs beside the new one during the upgrade (for example a worker not yet restarted), the messages it stores meanwhile get their Office text at the next start of the web server, the worker or `./archivum reindex`. Message rows are not rewritten, so no `VACUUM` is needed. If you rely on what a [legal hold](./retention.md#legal-holds)'s search filter finds in Office files (its number, mark and export), run `./archivum reindex` first. What the hold keeps does not depend on it. |
| A version without OCR of scans (before 1.12.0) | Nothing to run. The migration adds the OCR state to the attachment texts, without rewriting the table, and builds an index of the scans not yet recognised (one pass over the attachment texts). Until it is done it holds an exclusive lock on the attachment texts: searches and the text extraction of new mail wait. Measured on PostgreSQL 18 limited to 2 cores and 4 GB (in a Docker VM on a 10-core Apple M4 host) with 1,000,000 attachment texts (814 MB, 100,000 of them without text): 0.14 to 0.21 seconds with the rows in memory; from disk it takes as long as reading the table. Then serve and the worker recognise older scans in the background, newest first (see [Background jobs](#background-jobs)); `./archivum status` shows how many wait. To leave them unrecognised, set `ARCHIVUM_OCR=off` before the upgrade. With `WORKER_JOB_WORKERS=2` the worker's 768 MiB no longer suffices with OCR on (about 844 MiB at the peak, see [Hardware and budgets](#hardware-and-budgets)): raise its `mem_limit` (in a Compose override file), for example to 1024 MiB with `WORKER_GOMEMLIMIT=512MiB` (`mem_limit` − 2 × 128 − 192 − 64 MiB), or set `ARCHIVUM_OCR=off`. A `WORKER_GOMEMLIMIT` set in `.env` after the older docs (`576MiB`, `448MiB` for two) is 192 MiB too high with OCR on: lower it by 192 MiB. |
| A version without content encryption | Stop the web server and the worker before upgrading: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). The migration prepares database encryption per account, which a later version switches on; it encrypts nothing and changes no row's content. It adds a table for the content keys, a state column to the accounts, and empty columns for the encrypted form to the message rows, attachment texts and envelopes, without rewriting the tables; it checks the rules of the two forms on every row (one pass over each of these tables), builds nine indexes that stay empty until an account is encrypted (one pass each) and rebuilds the conversation index of the message rows (a sort of every message). Until it is done it holds an exclusive lock on the message rows, locations, attachment texts, envelopes and accounts: everything that reads or writes mail waits. Measured on PostgreSQL 18 limited to 2 cores and 4 GB (in a Docker VM on a 10-core Apple M4 host) with 1,000,000 messages (3.2 GB of message rows, 1,200,000 locations, 100,000 attachment texts, 120,000 envelopes): about 3.3 seconds with the rows in memory, writing about 115 MB of WAL. It reads the message rows seven times; when they have to be read from disk each time, expect a few minutes (about 4 minutes for 3.2 GB at 100 MB/s). From then on, while encryption at rest is on, `./archivum hold add`, `retention preview`, `retention show`, `retention confirm`, `account purge` and `account fill NAME` (the list of fills) need the archive key, as `export` does: they open the keyring at their start and refuse without it. Rolling the migration back (`./archivum migrate down`, for development, about 1 second for the same archive) is refused while a content key exists or an account's content is encrypted. |
| A version without message stores | Stop the web server and the worker before upgrading: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). The migration keys the message rows, their locations, attachment texts, extraction states, message jobs, deletion candidates and file removals by message store and hash instead of by hash, and puts every existing row into store 0; nothing else changes, and the files stay where they are. It rebuilds the keys and indexes of the message rows and checks the foreign keys, so it reads the message rows twice and the locations once, and holds an exclusive lock on these tables until it is done: everything that reads or writes mail waits. A web server or worker of the old version that still runs afterwards fails to store mail (PostgreSQL error 42P10) until it is replaced by the new version. Measured on PostgreSQL 18 with 2 cores and 1,000,000 messages (2.7 GB of message rows, 1,200,000 locations): about 4 seconds with the rows in memory, writing about 300 MB of WAL and up to about 130 MB of temporary files, with about 90 MB of memory for the migrating connection; when the rows are read from disk, expect up to about a minute. Rolling the migration back (`./archivum migrate down`, for development) takes as long, and is refused once a later version has stored a message outside store 0. |
| A version without the deduplication setting of customer groups | Stop the web server and the worker before upgrading: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). The migration gives every account a message store: the accounts of a group that has accounts share a store of the group, and that group waits for its [deduplication choice](./users.md#deduplication) (`./archivum group list`: `waiting`); inside such a group nothing changes. Groups without accounts are set to no deduplication and can still be changed; accounts without an owner get stores of their own. Existing rows and files stay where they are, in store 0, and are reused by the stores whose accounts hold them; the migration records that reuse in `store_holdings`, reading every location once, and holds an exclusive lock on the message rows, locations, accounts, users and groups until it is done: everything that reads or writes mail waits. Measured on PostgreSQL 18 (in a Docker VM on a 10-core Apple M4 host, data on disk) with 1,000,000 messages and 1,200,000 locations, all in one group that had accounts (1,000,000 holdings, 353 MB): about 14 seconds, writing about 430 MB of WAL. From then on new mail is stored per store, and a message that two accounts of a group without deduplication archive is stored, and counted, twice (see [Storage and quotas](#storage-and-quotas)). Moving an account to another group is refused while it uses its group's store or shares a row with another store ([Separate storage](./users.md#separate-storage)). Rolling the migration back (`./archivum migrate down`, for development) is refused once a message is stored outside store 0. |
| A version without the storage split | Before upgrading, run the [estimate query](#storage-after-the-split) to see what the split adds to the disk. The migration adds an index on the archive number of each message (one pass over the message rows, holding a lock that makes saves wait) and queues the [storage split](#storage-after-the-split) when a message stored before the upgrade is held by several stores; `serve` and `worker` run it in the background, and `./archivum status` shows its progress. Then choose for each group that waits: `./archivum status` and the log of `serve` name them. `./archivum group set-deduplicate NAME on` keeps the group's one shared copy and changes nothing else; `off` prints its estimate (messages, copies, bytes) and changes nothing; `off --yes` gives every account of the group its own store and lets the split copy what they share. The choice is fixed when made. Measured on PostgreSQL 18 (`postgres:18` with 3 GB, and the test with 1 GB, in containers pinned to 2 vCPUs with `--cpuset-cpus=0,1`, in the OrbStack VM of a 10-core Apple M4 Mac mini, data on the VM's disk; the host's own cores were not pinned; slower cores need longer; `MAIL_ARCHIVE_BENCH=1`, tests `TestMessageStoresMigrationCost`, `TestStoreSwitchCost` and `TestStoreSplitCost`): the migration takes about 1 second on 1,000,000 messages with the rows in memory (the index alone: 0.26 seconds, writing 19 MB of WAL and 19 MB of temporary files, 21 MB in size); the first time after loading the data it took 4.3 seconds. A switch of an account over 100,000 locations (median of three runs): 0.63 seconds and 67 MB of WAL for an account on its group's store, 2.2 seconds and 299 MB of WAL for one whose locations are on store-0 messages. The split, measured on 20,000 messages of 75,000 bytes held by two groups (the second group gets 20,000 copies; 1,431 MB written), with one job worker: about 36 copies and 2.5 MB per second (9 minutes 22 seconds; 10 minutes 13 seconds in an earlier run), so about 8 hours for 1,000,000 shared messages of this size if it stays linear. It used about 0.9 core for PostgreSQL and 0.06 core for the job of the two cores, the Go heap peaked 2 MB above its start, and it wrote about 0.5 MB of WAL per copy (10 GB for the 20,000), which the next backups and any WAL archive carry. See [Waiting groups](./users.md#waiting-groups). |
| A version before 1.11.0 (keepia Archive) | Before `./archivum migrate`: rename the keys and the variables of an override file and remove a pinned image of 1.10 or older, see [Upgrading from keepia Archive](#upgrading-from-keepia-archive). The variables are named `ARCHIVUM_*` now; the old `KEEPIA_ARCHIVE_*` names in `.env` keep working with a warning at start. |
| A version before 1.7.0 | Nothing more to run. The old `MAIL_ARCHIVE_*` names in `.env` keep working with a warning at start. See [Renamed variables](#renamed-variables-1-7-0). |
| A version before 1.6.0 | Nothing to run, if the web server has `ARCHIVUM_SECRET_KEY`. An instance that already has users counts as set up: a setup token never works on it, and encryption at setup leaves it alone. An instance with neither a user nor a message, on which encryption at rest was never turned on, counts as new: the web server and the worker refuse to start without an archive key (exit code `4`, `new instances start encrypted`). Then either configure the archive key (`ARCHIVUM_ARCHIVE_KEY_FILE`, see [The archive key](./getting-started.md#the-archive-key)), and the next start turns encryption at rest on; or create the first admin before the web server starts again (`./archivum migrate`, then `./archivum user add NAME --admin`), and the instance starts without encryption at rest until you turn it on (same section). `ARCHIVUM_ENCRYPTION_AT_SETUP=off` is for test instances only. The first start of 1.6.0 checks the secret key: if accounts with stored passwords or users with TOTP exist, the key must open them, otherwise the start is refused with exit code `4` (then configure the key the instance used, or see [`secret-key accept`](../reference/cli.md#secret-key)); then the database keeps a check value of the key, and every later start with another key is refused. A web server without a secret key no longer starts in browse-only mode: create one with `./archivum keygen`. The bundled `docker-compose.yml` no longer requires `ARCHIVUM_SECRET_KEY` in `.env`, because the key may come from a file instead (`ARCHIVUM_SECRET_KEY_FILE`, see [Configuration](../reference/configuration.md#docker-compose-only)), and no longer gives it to the worker service. |
| A version without deletion marks per customer group (before 1.6.0) | Stop the web server and the worker before upgrading: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). The migration only adds an empty table and is quick; it neither reads nor rewrites existing rows. Deliveries, syncs and search go on; retention runs and purges wait at most a moment while it adds its foreign keys (to `deleted_messages`, `deletion_runs` and `account_purges`). From then on a retention run marks every deleted message with the accounts and customer groups that held it, and a purge every purged message with the account and its group, so a deleted message is skipped only there (see [Deletion](../reference/cli.md#deletion) and [Security](../reference/security.md#login)). Deletions recorded before need no step: they count as deleted in every group that holds no copy. A process of a version before 1.6.0 that still runs after the migration behaves as before 1.6.0: its syncs, fills and deliveries skip and store messages as before, and its retention runs and purges record their deletions without accounts and groups, so these count in every group, and a purge of a message that another account keeps is not recorded at all. Rolling back the migration drops the marks: every recorded deletion counts in every group again, and messages purged while another account kept them are archived again. |
| A version without SMTP login (before 1.6.0) | Only with the SMTP server on (`ARCHIVUM_SMTP_LISTEN` set). `ARCHIVUM_SMTP_AUTH=required` is the new default: mail servers log in with an [SMTP secret](../reference/cli.md#smtp-secrets) over `STARTTLS`, and without `ARCHIVUM_SMTP_TLS_CERT` and `ARCHIVUM_SMTP_TLS_KEY` the web server and every `./archivum` command refuse to start, naming the variable. Add `ARCHIVUM_SMTP_AUTH=off` to `.env` **before** the upgrade: a setup that relies on the allowlist alone, such as a Postfix on the same host, then keeps working unchanged. To move to logins afterwards, in this order: upgrade with `off`; create a secret per smtp account (`./archivum account smtp-secret NAME --new`, which needs the new version's migration); change the mail server ([Log in with an SMTP secret](./journaling.md#log-in-with-an-smtp-secret)); put the certificate in place ([SMTP certificate](#smtp-certificate)); remove `off` from `.env` and run `docker compose up -d web`. A setup that already has a certificate starts in `required` mode and answers `451` to mail servers that do not log in yet: their copies wait in the queue (5 days by default) until they log in or `off` is set. The SMTP server now takes 16 connections at once instead of 10. |
| A version without storage usage (before 1.6.0) | Nothing to run. The migration adds the storage counters and an index over the hashes and sizes of the messages, and holds back every write of messages (syncs, SMTP deliveries, fills, imports, `reindex`) until it is done; searches and reads go on. It reads the message table once, from disk if it is not in memory. Measured on PostgreSQL 16 with 2 cores and 300,000 messages (511 MB of message rows): about 0.6 seconds with the rows in memory, about 4.5 seconds with them on disk (138 MB/s); for 1,500,000 messages (about 2.6 GB) expect about 3 seconds in memory and 20 to 30 seconds from disk. `serve` and `worker` migrate before they work (`serve` answers `503` until then); a separate worker or a `./archivum sync` from cron waits for the migration. With a large archive, stop the worker before the upgrade (`docker compose stop worker`). After the upgrade, `./archivum usage` shows the groups and accounts as `-` until the background jobs of `serve` or `worker` have taken the first snapshot, soon after their start. Rolling the migration back (`./archivum migrate down`) drops the storage figures and the group quotas. |
| A version without alert mail (before 1.6.0) | Nothing to run. The migration adds an empty table for the admins' addresses, columns to the alert outboxes and an index on the loss alerts; it is quick and changes no rows. Alert mail stays off until `ARCHIVUM_MAIL_URL` is set ([Email alerts](#email-alerts)). Rolling back the migration (`./archivum migrate down`, for development) drops the addresses and the queued alert mail. |
| A version without storage quotas (before 1.6.0) | Nothing to run. The disk reserve is on by default: while the file system of `ARCHIVUM_DATA_DIR` has less than 1 GiB free (`ARCHIVUM_MIN_FREE_DISK`), syncs, fills and imports pause and the SMTP server defers new mail with `452` instead of failing on a full disk. Set `ARCHIVUM_MIN_FREE_DISK=0` to turn it off. Quotas apply only once you set them (`ARCHIVUM_STORAGE_QUOTA`, `./archivum group set-quota`); see [Storage and quotas](#storage-and-quotas). Scripts that run `./archivum sync` or `./archivum import` should treat exit code 75 as "paused", not as a failure. Storage states and their alerts come from `serve`; a cron setup without it gets them from `./archivum sync` (see [Which process writes the states](#how-exact-the-limits-are)). |
| A version without attachment text per customer group (before 1.6.0) | Stop the web server and the worker before upgrading: `docker compose stop web worker`, then `./archivum migrate` and `docker compose up -d web` (`web worker` with the worker on). The migration adds a column to the message locations and an index over the few locations that do not show their attachment text yet; every existing location keeps what it shows. Building the index reads every location and holds an exclusive lock on the locations until it is done: everything that reads or writes them waits, also a web server of the old version that still runs (its deliveries, syncs and search). Measured on PostgreSQL 16 with 2 cores: about 0.2 seconds per 1,000,000 locations with them in memory, longer when they are read from disk. From then on, each customer group searches a message's attachment text only after an extraction for that group, so a message that a second group receives is extracted once more in the background (see [Security](../reference/security.md#login)). A process of a version before 1.6.0 that still runs after the migration behaves as before 1.6.0: its search shows attachment text as before, and the locations it stores show none until their extraction; the web server (with jobs on) or the worker of 1.6.0 queues those extractions at its start and every 15 minutes, and `./archivum reindex` once before it extracts, so they catch up after the old processes have stopped. Rolling back the migration (`./archivum migrate down`, for development) drops the column, and migrating up again shows the attachment text through every location. |
| A version without customer groups | Nothing to run. The migration puts every user, and with them every account, into one group, `Default`; existing shares stay. It adds a column and an index on the audit log, which every existing entry leaves empty: like the shared accounts index below, building it reads every partition and holds back audit log writes until it is done, about 0.1 seconds per 1,000,000 entries with the log in memory. With a very large audit log, stop the web server before `./archivum migrate` (`docker compose stop web`). For a shared instance, create a group per customer afterwards and move its users (see [Customer groups](./users.md#customer-groups)). Rolling back the migration refuses while more than one group exists. |
| A version without attachment search | Nothing to run. The migration only adds two empty tables and is quick; it neither reads nor rewrites the message rows, so deliveries and syncs go on (they wait at most a moment while it adds its foreign keys). Afterwards the web server, or the worker service if you run it, extracts the text of PDF and text attachments of older messages in the background, one message at a time and newest first, and logs at start how many are pending; new mail becomes searchable shortly after it is stored. About 17 ms per message with a typical PDF invoice (26 ms on average over a test corpus of 1,412 varied PDFs), and about 52 MB of database space per 10,000 PDFs with 3.5 KB of text each. `./archivum reindex` does the same at once in the foreground; it can run while the web server and syncs run, and can be interrupted and run again. Installations without the web server, which run only `./archivum sync` or `./archivum import` from cron, get attachment text only from `./archivum reindex` or from the worker service: run it after those commands, for example in the same cron job. While it extracts, the process needs up to 224 MiB more memory per worker (see [Hardware and budgets](#hardware-and-budgets)), and the first PDF after a start takes about 3 seconds once (see [Security](../reference/security.md#the-smtp-server)). Message rows are not rewritten, so no `VACUUM` is needed. If you rely on what a [legal hold](./retention.md#legal-holds)'s search filter finds in attachments (its number, mark and export), run `./archivum reindex` first: the background extraction goes newest first. What the hold keeps does not depend on it. |
| A version without shared accounts | Nothing to run. The migration adds an empty table and an index on the audit log. Building the index reads every partition of the audit log and holds back audit log writes until it is done, and with them the web server's reads and logins: about 0.1 seconds for 1,000,000 entries (253 MB) on PostgreSQL 18 with the log in memory, longer when it has to be read from disk. With a very large audit log, stop the web server before `./archivum migrate` (`docker compose stop web`). |

<a id="before-1-0-0"></a>

#### Before 1.0.0

The one-time steps of versions before 1.0.0, in the names of today's bundle: `./archivum` is the `./ma` of those versions, and the variables are `ARCHIVUM_*` (the old `MAIL_ARCHIVE_*` names keep working, see [Renamed variables](#renamed-variables-1-7-0)).

| When upgrading from | Run |
|---|---|
| A version without full-text search | `./archivum reindex` once, so older messages become searchable. |
| A version without recipient and attachment search | `./archivum reindex` once, so `to:`, `attachment:` and `has:attachment` find older messages. The migration itself is quick. Reindex reads every stored message file and updates every message row, so it takes a while on large archives and logs its progress; it can run while the web server and syncs run, and can be interrupted and run again. The table needs about twice its space until autovacuum has cleaned up; on large archives, `docker compose exec postgres psql -U mailarchive -c "VACUUM (ANALYZE) messages"` afterwards makes the space reusable right away. `./archivum migrate` and the web server point out when messages are still pending. |
| A version without conversations | `./archivum reindex` once, also if you ran it for recipient and attachment search. Until then older messages are not grouped and show no conversation. Reindex extracts everything again and rewrites every message row, the full-text index included: about 6 ms per message (10,000 messages of 8 KB text took 62 seconds in a test container with PostgreSQL 16), so roughly 10 minutes per 100,000 messages. The same notes as above apply: it can run alongside the web server and syncs, can be interrupted, and `VACUUM (ANALYZE) messages` afterwards helps large archives. |
| A version without login | `./archivum user add NAME --admin` once; until then the web UI only shows how to do it. This first user gets all existing accounts. |
| A version without separate users | Nothing. Existing accounts belong to the oldest admin; hand some to other users with `./archivum account move NAME --to USER`. `./archivum migrate` also encrypts the stored IMAP passwords again, bound to the account ID instead of the name (needs `ARCHIVUM_SECRET_KEY`; the web server does the same when it starts). Older versions cannot read these passwords: going back means entering them again with `account set-password`. |
| A version without 2FA | Nothing to run. Every admin must set up TOTP at the next web login and needs an authenticator app for it. Recovery codes and TOTP secrets depend on `ARCHIVUM_SECRET_KEY`: after changing the key nobody with 2FA can log in until `./archivum user reset-2fa NAME` resets it. |
| A version without sync alerts | Nothing to run. The migration counts each account's failed syncs since its last success. With `ARCHIVUM_NOTIFY_WEBHOOK_URL` set, accounts that are already failing are announced once after the upgrade. |
| A version without reconcile | Nothing to run. The migration only adds columns and an index. The first sync after the upgrade compares every folder with the server (one UID and flag listing per folder, no bodies; see [Reconcile](./syncing.md#reconcile)). Messages deleted on the server before the upgrade are found by it too. |
| A version without loss alerts | Nothing to run. The migration adds an empty table. |
| A version with the journal folder `INBOX` | Stop the web server before `./archivum migrate` (`docker compose stop web`): the migration renames the journal folder of every smtp account from `INBOX` to `JOURNAL` and records for every location of a fill which fill it came from, which locks the message locations table while it runs. Postfix keeps the copies queued meanwhile and delivers them when the web server is back; a web server of the old version that still runs after the migration answers them with `451` too. Retention rules on `INBOX` of smtp accounts are renamed with the folder; a rule on `JOURNAL`, which matched nothing, is removed and logged. Afterwards, links and scripts that name the folder `INBOX` of an smtp account (`./archivum export --folder INBOX`, the API's `folder`, saved URLs) need `JOURNAL`, and `./archivum account fill --prefix` and the API's `folderPrefix` are refused: fills write into `JOURNAL`. See [Journaling](./journaling.md#bring-in-the-mail-from-before-journaling). |
| A version without recurring fills | Nothing to run. The migration adds columns and an empty table; existing fills stay one-time fills. Switch one on in the web UI or with `./archivum account fill NAME --keep-running` (the password is asked for again); see [Keep importing](./journaling.md#keep-importing-recurring-fill). Rolling the migration back stops recurring fills and deletes their passwords; what they imported stays. |
| A version without imports into smtp accounts | Nothing to run; the migration adds a table, a column and an index and reads every message location once. See [Into an smtp account](./importing.md#into-an-smtp-account). |
| A version with `postgres:18-alpine` in `docker-compose.yml` (26.10-6 and earlier) | `./archivum migrate` rebuilds the database indexes once, before it applies the migrations; stop the web server first (`docker compose stop web`) and pause cron jobs that run `./archivum`, then `./archivum migrate` and `docker compose up -d web`. It prints `rebuilding all database indexes once` and takes about 15 seconds per 30,000 messages. This index rebuild is not `./archivum reindex`, which extracts message text for search. Until it has run, the other `./archivum` commands that use the database (except `./archivum migrate status`) and the web server refuse to start with `the database needs a one-time index rebuild`. That includes `./archivum backup`, so back up with the old bundle before you extract the new one. Installations that already ran the `REINDEX` by hand get one more rebuild; it is harmless. The bundle now uses the Debian-based `postgres:18` image, whose full-text search is more than twice as fast for less frequent words. It reads the existing volume as is, but sorts text differently: both images say `en_US.utf8`, yet the Alpine image (musl) sorts by code point and the Debian image (glibc) by language rules. Indexes on text columns built by the old image are in the wrong order for the new one, so lookups can miss rows and unique checks can miss duplicates until they are rebuilt. PostgreSQL does not warn about it, because the Alpine image records no collation version; `./archivum migrate` recognizes such a database by exactly that (no recorded collation version, while the server reports one) and records the rebuild in the database setting `mail_archive.collation_reindexed`. If the collation version changes later (a newer glibc in a later `postgres:18` image), `./archivum migrate` rebuilds again. If the rebuild stops with a duplicate key error, something wrote to the database before it ran: the message names the index and the key; restore the backup from before the upgrade (see [Restore](#restore)). Nothing is migrated then. If the database user is no superuser (the bundle's `mailarchive` is one), the rebuild works but recording it fails; the message then gives the `ALTER DATABASE ... SET mail_archive.collation_reindexed = '...'` command to run as a superuser, and the other commands refuse until it has run. For reference, the rebuild by hand, as a superuser: `docker compose exec -T postgres psql -U mailarchive -d mailarchive -c "REINDEX DATABASE mailarchive"` (without the `ALTER DATABASE` from the message, `./archivum migrate` does not know it ran and rebuilds once more). `ALTER DATABASE ... REFRESH COLLATION VERSION` is not needed and fails with `invalid collation version change`; only a restore from a dump into a new volume starts a database that no longer depends on the C library, because a new volume gets the builtin locale (see [Database locale](#database-locale)). |
| A version that believes `X-Forwarded-Proto` from any client (26.10-11 and earlier) | Behind a proxy that does not connect from loopback, set `ARCHIVUM_TRUSTED_PROXIES` to its address before or right after the update. With Docker Compose and Caddy or `tailscale serve` on the host, that is the gateway of the Compose network (see [Behind a reverse proxy](./audit-log.md#behind-a-reverse-proxy)). Otherwise the session cookie is no longer `__Host-` and `Secure`, and HSTS is not sent; logging in keeps working, and the server logs a warning once that names the proxy's address. Sessions: over HTTPS only the `__Host-` cookie logs in, over plain HTTP (which includes a proxy that does not count) only the plain one. With the variable set at the update, existing `__Host-` sessions keep working. Without it, requests count as plain HTTP, so users log in once more and get the plain cookie; once the variable is set, requests are secure again, that plain cookie is ignored, and users log in once more. The login limits, the invalid-key limit and the passkey-start limit now count IPv6 clients per `/64`. |
| A version without passkeys | Nothing to run. To use passkeys, set `ARCHIVUM_PUBLIC_URL` to the address you open in the browser (Compose defaults to `http://localhost:WEB_PORT`). Passkeys are bound to its host name: after changing it, remove the passkeys (`./archivum user remove-passkeys NAME`) and register them again. |

### Database locale

New installations create the database with PostgreSQL's builtin `C.UTF-8`
locale (`POSTGRES_INITDB_ARGS` in `docker-compose.yml`). How text sorts then
does not depend on the C library of the `postgres` image, so an image update
cannot invalidate the indexes. Names in lists that PostgreSQL sorts
(accounts, users, retention overview) sort by code point: capital letters
before lower case, umlauts last. The folder tree is sorted in the browser
and is not affected. Full-text search, trigram matching and
case-insensitive matching behave as before.

The setting is read only when a new database is created. An existing
database keeps its locale and its sort order, and `./archivum migrate` keeps
watching for a database created by the `postgres:18-alpine` image of versions
before 1.0.0 (see [`migrate`](../reference/cli.md#migrate)). The first
`docker compose up -d` after an upgrade recreates the `postgres` container
once, because its environment changed; the volume and the locale stay. A
restore into a new volume (after `docker compose down -v`) gets the builtin
locale; `pg_restore` rebuilds every index, so that is safe.

## Background jobs

Some work runs in the background, after the message that caused it is
stored: the first is extracting the text of attachments for search. Syncs,
imports and journaling never wait for it. The jobs are kept in the database,
so a restart loses none: a job that was running is handed back at shutdown,
and one whose process crashed is retried about a minute later (its lease
expires), with a growing pause between attempts. After a kind's attempts
(three for attachment text) the job is given up as **failed**, so a document
that crashes the process every time cannot keep it busy; the message stays
archived and searchable by everything else.

**By default the web server runs them**, one at a time
(`ARCHIVUM_JOB_WORKERS=1`); nothing needs to be set up. `./archivum status`
shows the queue in its last line, for example
`jobs: attachment_text 12 queued (oldest 3m), 1 running, 2 failed`, or
`jobs: none`. Failed jobs are queued again with
`./archivum jobs retry attachment_text`, for example after an upgrade that fixes
the cause (written to the [audit log](./audit-log.md) as `jobs.retry`).

Each customer group searches a message's attachment text only after an
extraction for that group (see [Security](../reference/security.md#login)), so
a message that a second group receives is extracted once more. The web
server with jobs on and the worker check at their start and every 15
minutes that no message waits for such an extraction without a job, and
queue the ones that do (log line `attachment text: repaired locations`);
`./archivum reindex` does the same once before it extracts. This catches up on
what a process of a version before 1.6.0 stored while it still ran after
the upgrade. Installations that run only `./archivum sync` or `./archivum import` from
cron get it from `./archivum reindex`.

**A separate worker** runs them in a container of its own, with its own
memory limit, so a large document can never take memory from the web
server. Hosted instances should use it. In `.env`:

```sh
COMPOSE_PROFILES=worker   # start the worker service with the others
WEB_JOB_WORKERS=0         # the web server runs no jobs
#WORKER_JOB_WORKERS=1     # jobs the worker runs at a time (1-8)
```

Then `docker compose up -d web worker`. The web server logs
`jobs off in this process`, the worker `worker on`. Set both variables: with
the profile on and `WEB_JOB_WORKERS` left at 1, both run jobs, which is
correct, but the web server then needs the extraction memory too. With
`WEB_JOB_WORKERS=0` and no worker running, nothing is extracted, and
[`/healthz/jobs`](#healthz-jobs) turns `degraded` after 30 minutes. The
worker can also run outside Compose (`archivum worker`); several
workers, on several hosts, share the queue safely.

**Scanned PDFs (OCR).** A PDF without a text layer (a scan) is recognised
in German and English after its text extraction, by a pool of its own in
the same process: one OCR job at a time per process that runs jobs, beside
the `ARCHIVUM_JOB_WORKERS` slots, so new mail's text never waits behind a
long scan. It is on by default; `ARCHIVUM_OCR=off` in `.env` turns it off
in web, worker and the CLI (then `docker compose up -d`). With OCR off,
scans are not searchable by their content and no new mail queues OCR;
OCR jobs already queued stay queued until it is on again. A scan whose
recognition broke off when its process died (an out-of-memory kill) goes
back to the queue once its lease has run out, after about a minute, also
with OCR off. That counts as one of its three attempts. Queued OCR
jobs do not hold back the storage split, separations or the switch of
database encryption: those copy or move such messages, and a copy whose
scans still wait gets an OCR job of its own (also with OCR off, where it
waits like the others). The log at start
says `attachment OCR on` or `attachment OCR off in this process`.

- **Older scans** are recognised after the upgrade, newest first, by the
  OCR backfill, which serve and worker queue at their start while copies
  wait. Recognition takes about 8 to 10 seconds per A4 page of one core
  (measured on 2 cores, emulated amd64; a native host is faster), at most
  50 pages per PDF, and runs once per copy: a message held by several
  [message stores](#storage-after-the-split) is recognised once in each.
  1,000 scanned pages take about 2.5 hours; a large archive's backfill can
  take days. `./archivum status` shows
  `attachment OCR: N message copies pending, recognised in the background`
  until it is done (with OCR off:
  `attachment OCR off: N message copies with attachments not recognised (ARCHIVUM_OCR=off)`;
  right after the upgrade that count also includes attachments that are
  not scans, until OCR has looked at them once).
- **`./archivum reindex`** extracts text but recognises no scans: it queues
  their OCR, and serve or the worker do it.
- **Failures:** a scan that crashes the process three times fails like a
  text job. If the OCR module cannot be loaded in a process, its OCR jobs
  fail at once, and `./archivum status` says
  `attachment text: OCR unavailable for N message(s)`: read the error in
  the log of serve or worker, restart it, then
  `./archivum jobs retry attachment_ocr`. A message whose file cannot be
  opened, or not read to its end, fails with `message file unreadable`;
  after a restore of the file the same command recognises its remaining
  scans.
- **Office files of older mail** (after the upgrade to 1.13.0) are extracted by the same backfill, newest first, without reading their PDFs again; see [One-time steps](#one-time-steps).
- **Address keys of older envelopes** (after the upgrade to 1.14.0): the
  job `envelope_address_keys` gives every envelope stored before the
  upgrade its address keys, 500 at a time, in the order they were stored,
  once. `./archivum status` shows `address keys: N envelopes left` (an
  estimate, counted when the job starts) until it is done. A sealed
  envelope of an account with content encryption that does not open is
  skipped and logged with its location, and status says
  `address keys: N sealed envelope(s) did not open and have none; see ./archivum verify`
  for a day after the job ends. Such an envelope never gets keys, so its
  message is not opened by an [address](./users.md#access-by-address), and
  `N envelopes left` reaching 0 does not mean that every envelope has keys;
  `./archivum verify` keeps reporting it. Without open content keys the job retries
  with a growing pause, for days, and then fails; serve and the worker
  queue it again at their next start, or run
  `./archivum jobs retry envelope_address_keys`. See
  [One-time steps](#one-time-steps).

### Hardware and budgets

The smallest target is a host with **4 GB of RAM and 2 cores** for
PostgreSQL, the web server and the worker together. It is enough for up to
about 500,000 messages. As a rule of thumb, add 1 core and 4 GB of RAM for
every further 500,000 messages:

| Messages | CPU cores | RAM |
|---|---|---|
| up to 500,000 (minimum) | 2 | 4 GB |
| up to 1,000,000 | 3 | 8 GB |
| up to 1,500,000 | 4 | 12 GB |
| up to 2,000,000 | 5 | 16 GB |

Searches for common words take longer the larger the archive is. Real mail
with long texts and [encrypted accounts](#content-encryption-per-account) can
need more.

The memory of the smallest target is split like this:

| Share | Budget | Basis |
|---|---|---|
| Kernel, Docker, other processes | 512 MiB | reserved |
| PostgreSQL (its processes, not the page cache) | 1024 MiB | the defaults of the `postgres:18` image: `shared_buffers` 128 MiB, about 15 connections (web server, worker and CLI) of 10-20 MiB each, `work_mem` 4 MiB per sort, autovacuum; about 550 MiB, with headroom for index maintenance |
| Web server without jobs | 768 MiB | syncs, fills, SMTP, the web UI |
| Background jobs (one worker plus OCR, in the web server or separate) | 768 MiB | the `mem_limit` of the worker service, below |
| Page cache | 1024 MiB, not reserved | everything not used; search indexes are read from it |

Per job at a time (a worker slot), extracting a document takes up to
224 MiB: up to 96 MiB of WebAssembly memory for the PDF reader (outside the
Go heap; the budget keeps the 128 MiB the design allows), the attachment and
its text twice over for the garbage collector (52 MiB), and 32 MiB for the
reader's instance. The process needs 96 MiB when idle, and once after each
start 340 MiB while it compiles the PDF reader (measured 310–332 MiB with
go-pdfium v1.21.4). So the peak with c workers is the larger of
96 + c × 224 and 96 + 340 + (c − 1) × 224 MiB: 436 MiB with one, 660 MiB
with two, 884 MiB with three. An Office file (Word, Excel, PowerPoint,
OpenDocument) is read in Go's own memory, without the PDF reader, and needs
at most about 131 MiB (measured with the largest file the limits allow),
less than a PDF, so the figures hold for any mix. Without OCR, 768 MiB
holds up to **two workers**.

**With OCR on** (the default) the OCR pool adds up to about 300 MiB while a
scan is recognised: 192 MiB of WebAssembly memory for the recognition
(outside the Go heap; the worst page measured needs 157 MiB), its instance,
and the PDF and page in Go memory. The OCR module's compiled code adds
about 2 MiB when idle; it compiles in under a second, after the PDF reader,
before any job, with a peak of about 60 MiB. Measured in a 4 GB, 2-core
container: about 93 MiB idle after both compiles, and at most 281 MiB
while a document is recognised. So the peak with c workers is about
96 + c × 224 + 300 MiB: 620 MiB with one, 844 MiB with two. 768 MiB holds
**one worker plus OCR**; for two, raise `mem_limit` and
`WORKER_GOMEMLIMIT` with them. Each process that runs jobs opens one more
PostgreSQL connection for the OCR pool, within the budget of about 15.

**One PDF at a time per process.** A process reads only one PDF at a time,
whatever `ARCHIVUM_JOB_WORKERS` says; a second worker slot in the same
process extracts Office, text, CSV and HTML attachments beside it. This
keeps two documents, possibly of different users, out of the PDF reader at
the same time (see [Security](../reference/security.md#the-smtp-server)). For more PDF
throughput, run a second worker *process*: another worker service or
`archivum worker` with its own memory limit, not `WORKER_JOB_WORKERS=2`.

- **The worker service** has `mem_limit: 768m` and `cpus: 1.0`: PostgreSQL
  and the web server keep the other core. A container's memory limit also
  counts the page cache of the files it reads, which the kernel reclaims
  before it would end the process.
- **`GOMEMLIMIT`** (Go's soft heap limit) is `mem_limit` − c × 128 MiB −
  192 MiB (OCR) − 64 MiB: 384 MiB for one worker (the default,
  `WORKER_GOMEMLIMIT`). With `ARCHIVUM_OCR=off` it is `mem_limit` −
  c × 128 MiB − 64 MiB: 576 MiB for one worker, 448 MiB for two. The compile
  right after a start can go above it for a moment; the limit is soft, so
  that only costs some garbage collection then.
- **More workers** only on hosts with at least 4 cores: each needs a core
  and 224 MiB more. Raise `mem_limit` and `WORKER_GOMEMLIMIT` with them. For
  PDFs, a second worker process helps; a second slot in one process does
  not.
- **The web server** sets no memory limit by default, as before. Hosts that
  want one and run the jobs in the web server give it 1536 MiB with
  `GOMEMLIMIT=1152MiB` (`1344MiB` with `ARCHIVUM_OCR=off`).
- **Waiting time:** with one worker, new mail waits behind at most one
  running job of older mail, which ends within its time limit. OCR runs
  beside it: in the worker it shares `cpus: 1.0`, so new mail's text can
  take up to about twice as long while a scan is recognised, but never
  waits for it.

**Storage usage** (`./archivum usage`, see
[Storage usage](../development/architecture.md#storage-usage)) costs, measured on
PostgreSQL 16 pinned to 2 cores, with 300,000 messages in 166 accounts and
21 groups (750,000 locations); PostgreSQL 18 was not measured:

| What | When | Cost |
|---|---|---|
| Row locks of a save (account and owner, `FOR KEY SHARE`) | every save transaction | under 0.03 ms and about 120 bytes of WAL |
| Group figure of a save | every save that inserts message rows | no query: the save adds the sizes of the rows it inserted, one delta row per batch, whatever other stores hold |
| Snapshot (`usage_refresh`) | hourly, and after moves, purges, deletion runs, imports and restores | 4 seconds of one core, up to 175 MiB of PostgreSQL memory (`work_mem` 32 MB; each hash may use up to 64 MB, as PostgreSQL's `hash_mem_multiplier` is 2) and 220 MiB of temporary files; at 1,500,000 messages about 12 seconds, 650 MiB of temporary files and up to about 300 MiB of PostgreSQL memory (about 190 MiB of hash nodes plus tuplestores and sorts of up to 32 MiB each) |
| Fold (`storage_fold`) | every 5 minutes | under 25 ms |
| The index over hashes and sizes | on disk | about 100 bytes per message: 30 MB per 300,000 messages |

The snapshot's memory fits in the headroom of PostgreSQL's share above; it
runs in one job slot after the work of new mail.

**Legal holds over encrypted accounts.** Each matching of filter holds (a
hold added in the web UI or with `./archivum hold add`, a deletion proposal or
run, a purge) reads the encrypted accounts' messages in the holds' scopes
once, for all holds together, and decrypts their subjects, senders,
recipients and attachment names, never bodies or attachment texts.
Measured on PostgreSQL 18 limited to 2 cores and 4 GB, per 100,000
encrypted messages: 0.6 to 0.7 s for one hold and 0.14 to 0.19 s per
further hold for a word, a name or an attachment name; a hold whose word
is in nearly every message costs its matches on top, about 1 s per 100,000
messages it holds. On the target's slower cores, per 1,000,000 encrypted
messages (the estimate, pklnx/archivum#50): 13 to 21 s for one hold and 3 to 6 s per further hold (10 holds
39 to 70 s), and 39 to 59 s for a hold on a word in every message, 24 to
36 s per further such hold, on top of what the unencrypted accounts'
messages cost as before. The web server matches the hold an admin adds,
and a deletion proposal, inside the request, within its 5-minute limit:
10 holds on words in nearly every message over 1,000,000 encrypted
messages take 4 to 6.5 minutes and can pass it, as such holds already do
over 1,000,000 unencrypted messages (35 to 50 minutes on the target,
pklnx/archivum#95). These figures are
for holds whose matches are stored already, as at a deletion proposal;
adding a hold also stores its matches: for a word in every message about
1.5 to 2.5 minutes per 1,000,000 encrypted messages (3.5 to 5 minutes per
1,000,000 unencrypted ones on the target, measured at 1 min 43 s on the
bench host, pklnx/archivum#95). The process holds
one batch of 2,000 messages, about 2 MiB, and for each word without a
negation the messages it is in, about 100 to 200 MB for a word in
1,000,000 messages (see
[Search and holds on tokens](../development/architecture.md#search-and-holds-on-tokens)).

**The content encryption job.** Switching an account's content encryption
on or off converts its existing messages in the background, in one job
slot below new mail, in batches of 200 messages or 32 MiB of content. Per
message it computes the search words (as a reindex does), seals or opens
the values, and updates the row with its index entries. Measured with
20,000 messages of about 1.5 KB, a tenth with an attachment text of about
2 KB (`TestContentCryptCost`, pklnx/archivum#109), on one development
machine with PostgreSQL 18 not limited to 2 cores:

| Direction | Rate | WAL written |
|---|---|---|
| Switching on (seal) | about 666 messages per second (about 2.5 minutes per 100,000) | 174 MB, about 8.7 KB per message |
| Switching off (open) | about 1,180 messages per second (about 1.4 minutes per 100,000) | 93 MB, about 4.7 KB per message |

Expect two to three times as long on the target's slower cores: up to
about 10 minutes per 100,000 messages to switch on. The process holds at
most one batch and its other form, about 64 MiB. The converted rows stay
in the tables as dead row versions until autovacuum, which reuses the space
but does not return it to the disk; an encrypted message's search data
takes about 25 % more room than an unencrypted one's, plus 35 bytes per
sealed value, and its sealed text no longer compresses in dumps. An account
on a group's message store is separated first, at the cost of
[a separation](./users.md#deduplication).

### Offline copies on devices

A native app that keeps an
[offline copy](../reference/api.md#offline-copies) fetches it in answers of
up to 2 MiB of text or 32 MiB of files. The web server makes one of them at a
time and lets further devices wait. While a device makes its first copy, the
web UI and the intake of mail are slower all the same; afterwards it only
asks for changes.

A reverse proxy in front of archivum must wait **at least 2 minutes** for an
answer: up to 60 seconds for a turn and up to 30 seconds for the answer. With
a shorter limit, devices get errors while others copy. In nginx that is
`proxy_read_timeout`, whose default is 60 seconds.

Measured with 1,000,000 synthetic messages (18 GB of files, 10 GB of
database) and two devices of two users. PostgreSQL 18 and the web server
shared 2 cores and 4 GB, less than
[Hardware and budgets](#hardware-and-budgets) recommends for that many
messages, in one container of a virtual machine, on a computer that did other
work as well. The figures are a guide, not a promise:

| What | Measured |
|---|---|
| First copy of 750,000 messages, nothing else asked of the archive | 10 minutes (each device at its limit of 600 requests a minute), 6 to 7 minutes of processor time, 29 GB read from the disk |
| Intake over SMTP while devices make their first copy, against 30-second periods of one run without them, just before and after | 24 to 29 % fewer messages a minute (medians of three runs) |
| Intake by an IMAP sync meanwhile | 22 to 40 % fewer (medians of three runs) |
| Web UI meanwhile | a typical (median) list took 94 instead of 62 ms in one run and 68 instead of 50 ms in another, a typical search 0.76 instead of 0.57 and 0.55 instead of 0.43 seconds; the slowest 5 % varied too much to compare |
| List of what to copy, nothing else asked of the archive | 53 pages of 1,000 messages a second, 28 right after a start |
| Check for changes | typically 3 ms without changes, 6 ms during a first copy; mostly 0.04 to 0.5 seconds for 1,000 changes, longer when the machine is busy |
| Memory of the web server for the answers | about 14 MiB more with ordinary mail, up to 65 MiB with the largest texts of encrypted accounts, within the 768 MiB above |
| Audit log | about 80 bytes for each message an entry names, plus about half a KB for the entry. A first copy names each message once for its text and once for its file |
| Change log | about 180 bytes for each change of a message's flags or folder, deleted after 70 days |
| Comparing a folder of 80,000 messages with the server when every flag has changed | 3.7 instead of 1.5 seconds with the change log |

With 250,000 messages, a first copy of 40 % of them on one device took 2
minutes, and a typical search for a common word 0.29 instead of 0.22 seconds
while two devices copied.

The first copy reads every message's file and text once. If the intake must
not slow down, let devices make their first copy at a quiet time.

**Changes that do not reach the devices.** Devices get a change only after
every database transaction that began before it has ended. A transaction that
wrote something and was left open anywhere on the PostgreSQL server, also in
another database, such as one in a `psql` session or a forgotten prepared
transaction, therefore holds back newer changes for all devices; nothing is
lost. After 15 minutes the hourly housekeeping of the web server logs `the
feed of offline copies is held back by an open database transaction` with the
time the oldest change has waited. Find the transaction and end it:

```sql
SELECT pid, datname, state, xact_start, query FROM pg_stat_activity
WHERE backend_xid IS NOT NULL ORDER BY xact_start;
SELECT gid, database, prepared FROM pg_prepared_xacts;
```

## Storage and quotas

The operator limits the storage of the instance and of each customer group.
What counts is **message bytes**: the size of each stored copy of a
message, counted once however many folders hold it. Mail is stored per
message store: a group that deduplicates has one store for all its
accounts, so a message that several of its accounts archive is one copy and
counts once; in a group without deduplication (the default) every account
has its own store, so the same message archived by two accounts is two
copies and counts twice (see [Deduplication](./users.md#deduplication)). A
message that two groups hold counts fully for each. Messages archived before
the upgrade to message stores that several stores hold stay one copy, which
counts for each store's group, until the
[storage split](#storage-after-the-split) has copied them. `./archivum status` prints the instance's stored copies. The
database and the extracted attachment texts are shown by `./archivum usage` but
not counted.

Besides the message rows, each store that reuses a copy of another store
(the shared copy of mail archived before the upgrade) has a row per message
in `store_holdings`, about 400 bytes with its two index entries (measured
on PostgreSQL 18: 401 MB for 1,000,000 rows, 126 MB of them the table), so
about 400 MB for 1,000,000 messages that an upgraded group reuses. Mail
stored after the upgrade adds no such rows.

| Limit | Set with | Applies to |
|---|---|---|
| Instance quota | `ARCHIVUM_STORAGE_QUOTA` ([Configuration](../reference/configuration.md)) | the exact total of the instance, and so every group |
| Group quota | **Edit quota** on the [Storage page](./web-ui.md#storage), or `./archivum group set-quota NAME SIZE` (`none` removes it; [CLI](../reference/cli.md#groups)) | the group's figure; never above the instance quota |
| Disk reserve | `ARCHIVUM_MIN_FREE_DISK` (default `1GiB`, `0`: off) | the free space of the file system of `ARCHIVUM_DATA_DIR`, also without a quota |

Group quotas may add up to more than the instance quota; `./archivum usage` shows
their sum. A group without a quota, and an account without an owner (they
exist only before the first user), are limited by the instance quota and
the disk reserve alone. If `ARCHIVUM_STORAGE_QUOTA` is lowered below a
group quota, `serve` logs a warning at start; the instance quota then
applies first.

### Storage after the split

The upgrade to message stores leaves the messages archived before in one
shared copy, store 0, which every store that holds them reuses. The
**storage split**, a background job that `serve` or `worker` queues at start,
gives every further store its own copy: a file in the store's directory and
a database row, with the original's archive number and attestation
([GoBD export](./gobd-export.md)). The store whose account archived the
message first keeps the original. Groups that wait for their
[deduplication choice](./users.md#waiting-groups) keep one store for the
group, so after the upgrade the split copies only messages that several
groups hold; a group's later choice "off" lets it copy the messages several
of the group's accounts hold. A [separation](./users.md#separate-storage)
moves or copies the messages of one account.

- **Figures.** Every copy counts for its store's group. A group that waits
  or deduplicates keeps its figure: it counted the shared copy before. The
  instance figure (`./archivum status`) rises by the copies across groups. A choice
  "off" raises the group's figure by the copies among its accounts. A group
  close to its quota can be `full` afterwards; new mail then waits, the
  split and separations go on (they add no mail).
- **`store_holdings`** loses a row per copy; after the split, only stores
  that reuse a store-0 row alone keep theirs.
- **Disk reserve.** The jobs pause while the free space is below
  `ARCHIVUM_MIN_FREE_DISK` (`disk_low`) and go on when it is back.
- **Progress.** `./archivum status` (`storage split: 41 % (12,345 of 30,000
  messages examined), 812 copies, 2.1 GiB written`), `GET /api/status`
  (admins), and a log line every 10,000 messages. A message whose file is
  missing or damaged is skipped and counted; `./archivum verify` names it
  (`shared-row`, `missing` or `corrupt`). Restore the file, then run
  `./archivum storage split`: it starts the split and every open separation
  afresh at once, from their first message; a split that has not ended
  keeps the copies it counted. Without it, a separation looks again after
  its next pause; the split, which ends after skipping a file, looks again
  only at the next start of `serve` or `worker`. Messages with an open
  deletion run, a queued attachment extraction or a scan being recognised
  at that moment wait for it (a recognition whose process died holds a
  message for about a minute at most, also with OCR off): nothing is copied for them, and the job walks over them again after a pause, 5
  minutes after the first walk and longer after each further one (at most
  about 3 hours), without counting them twice. Scans that only wait for
  OCR hold nothing back: a copy of such a message waits for OCR too and
  gets its own place in the queue.
- **Retention and holds.** Each copy follows the rules and legal holds of
  its own group. Before the split, a shared copy stayed while any group
  that held it kept it (a hold of one group kept it for all); after the
  split, a group's copy can become a deletion candidate of that group
  although another group's copy is held. What each user sees does not
  change.
- **Cost.** Each copy reads the original file, checks its hash, writes the
  new file and syncs it, then inserts the row and its attachment text and
  moves the store's locations, in one transaction per message, at the
  priority of background work below new mail. Memory stays constant: 200
  messages per step, one file at a time, streamed. A switch of an account to
  its own store (a choice "off" runs one per account, a separation one) is
  one statement in PostgreSQL over the account's locations; the account's
  saves wait for it. The figures (time and WAL per 100,000 locations, and the
  split's rate) are in the row "A version without the storage split" of
  [One-time steps](#one-time-steps); the next backups grow by the WAL. A separation's move writes the file into the new store
  and updates the row; the old file is removed after
  `ARCHIVUM_RETENTION_FILE_GRACE`, so for that time the file is on
  disk twice.

To estimate before upgrading what the split adds, run this read-only query
on the database of the old version, for example saved as `estimate.sql`:
`docker compose exec -T postgres psql -U mailarchive -d mailarchive < estimate.sql`.
It reads every location once, in one hash aggregate,
which spills to disk at the default `work_mem` and can take minutes with
millions of locations; it takes no lock beyond reading:

<!-- split-estimate -->
```sql
SELECT count(*) FILTER (WHERE stores > 1) AS messages_split,
       coalesce(sum(stores - 1), 0) AS copies,
       pg_size_pretty(coalesce(sum((stores - 1) * size), 0)) AS files_added,
       pg_size_pretty((coalesce(sum(stores - 1), 0)
           * (pg_total_relation_size('messages') + pg_total_relation_size('attachment_texts'))::numeric
           / greatest((SELECT count(*) FROM messages), 1))::bigint) AS database_added
FROM (SELECT m.size, count(DISTINCT coalesce(u.group_id, -a.id)) AS stores
      FROM messages m
      JOIN message_locations l ON l.message_sha256 = m.sha256
      JOIN folders f ON f.id = l.folder_id
      JOIN accounts a ON a.id = f.account_id
      LEFT JOIN users u ON u.id = a.owner_id
      GROUP BY m.sha256, m.size) s;
```

It counts per message the groups that hold it (an account without an owner
counts as a group of its own). For the figure if every group chose "off",
replace `count(DISTINCT coalesce(u.group_id, -a.id))` by
`count(DISTINCT a.id)`. `files_added` is the message bytes; with
encryption at rest each file adds its small envelope. `database_added`
assumes the average row, its attachment text and index entries; the WAL
written is about the same again, and the next backups grow by both. After
the upgrade, `./archivum group set-deduplicate NAME off` prints the estimate of
one group.

### States

Every limit has a state. The [Storage page](./web-ui.md#storage), `./archivum usage`
and `./archivum group list` show them; admins get a banner from `warn` on, a
group's members one from `full` on that says only that new mail is not
archived.

| State | From | What happens |
|---|---|---|
| `ok` | below the warn share | nothing |
| `warn` | `ARCHIVUM_STORAGE_WARN_PERCENT` of the quota (80 %) | nothing yet; time to raise the quota or free space |
| `full` | 100 % of the quota | IMAP syncs, fills and imports of the group (for the instance: of every group) pause. The SMTP server still accepts journal mail, with a warning in the log. |
| `overflow` | 100 % plus `ARCHIVUM_STORAGE_SMTP_OVERFLOW_PERCENT` (10 %) | as `full`, and the SMTP server defers the group's journal mail with `452 4.3.1` |
| `disk_low` | free space below the reserve (instance only) | as `overflow`, for every group |

A state is left only once the figure is 1 % of the quota below the
threshold that set it (for `disk_low`: once the free space is 1 % of the
reserve above it), so a figure around a threshold does not flip the state.
An account's state is the worst of its group's, the instance's and the
disk's. Reading, searching, logins, retention, purges, legal holds, exports
and background jobs go on in every state; storage never gets a 5xx, and
nothing is dropped.

### What pauses and how it resumes

- **IMAP syncs.** The schedule skips the accounts of a full group, and logs
  each pause and its end once. A sync that is running checks before each
  message, before it is written to disk: when the limit is reached it saves
  what it fetched, stops before the next folder and records the run as
  `partial` with the error `storage_full: the storage limit is reached; …`.
  The account's failure streak is unchanged and no alert is sent, and while
  it is paused it is never stale. `/healthz/sync` lists it under `paused`
  (see below). The next run continues from the last message stored. Mail
  that is deleted on the server while syncs are paused is not archived.
- **Manual syncs.** `POST /api/accounts/{name}/sync` and `POST /api/sync`
  answer `409` with `{"code":"storage_full"}`, the same for every limit.
  `./archivum sync` prints `paused: …` with the limit and exits with code 75.
- **Fills.** A fill stops before the next message, saves what came before
  and stays running; nothing ends and its health is unchanged. The web
  server continues it once space is freed (it checks every minute).
  Recurring fills start no new run while paused. `./archivum account fill`
  exits with 75.
- **Imports.** `./archivum import` refuses to start, or stops with
  `storage quota of group NAME reached after N messages; run the same
  command again once space is freed`, and exits with 75. What it read is
  saved; running it again adds only what is missing.
- **SMTP journaling.** From `overflow` on (and at `disk_low`) a recipient
  of the group gets `452 4.3.1 insufficient system storage, try again
  later` at `RCPT`; the sending server keeps the copy queued and retries.
  See [Journaling](./journaling.md#storage-limits).

Exit code 75 (`EX_TEMPFAIL`) lets a cron wrapper tell a pause from a
failure.

A raised quota (**Edit quota** on the Storage page, `./archivum group set-quota`,
or a larger `ARCHIVUM_STORAGE_QUOTA` after a restart) or freed space
takes effect within 10 seconds in every process (a quota set on the Storage
page at once in the web server); paused syncs resume at their next
scheduled run, a manual sync at once.

### How exact the limits are

Every process that stores mail (`serve`, `./archivum sync`, `./archivum import`,
`./archivum account fill`) reads the figures of the instance and of every group
every 10 seconds, in one statement, and adds what it stored since. A sync,
fill or import counts each message as soon as it is written, before its
batch is saved, so it stops within one message of a limit. Messages the
group already holds count only until their batch is saved, and a refusal
they cause saves the batch and asks again, so a sync's or an import's own
known mail never pauses it (a fill waits for the next check, a minute
later). This holds per writer: another writer's files that are not saved
yet, in the same process (in `serve`, a fill next to a sync) and near a
limit, can pause a sync or import once, early, never late; the next run
goes on.

**Which process writes the states.** One process at a time writes the
states, from the database figures alone, under a row lock; it logs each
transition as `storage state changed`, and each transition is a
[storage alert](#storage-alerts). `serve` takes this role (an advisory lock,
the storage state writer) at its first read and keeps it while it runs,
and wakes its notifier after each transition, so the alert goes out at
once. A command (`./archivum sync`, `./archivum import`, `./archivum account fill`) writes
the states only while no `serve` runs, at its reads every 10 seconds and
once more at its end; `./archivum sync` then sends the alerts at its end, the
others leave them to the next `./archivum sync` or `serve`. While `serve` runs,
the commands decide the same states in memory from the persisted ones and
the figures, with their own settings: a command run with a changed `.env`
before `serve` restarts pauses by its own limits but never changes the
persisted state or sends an alert. `serve` holds the lock on a database
connection of its own, not one of its pool, and checks it at every read:
after a PostgreSQL restart it takes the lock again at its next read, and
a read without the lock writes nothing. Without `serve`, two commands
running at the same time with different settings (for example one started
with the old `.env` and one with the new) can each write the state their
own limits call for, so the state, and its alerts, can go back and forth
while both run; run commands with the same `.env`.

- **The instance** figure is exact at all times. A process stops at most
  one message past the quota, plus what other processes stored in the last
  10 seconds.
- **A group's** figure is exact after each usage snapshot (hourly, and soon
  after moves, purges, deletion runs, imports and restores; see
  [Storage usage](../development/architecture.md#storage-usage)). In between
  it counts what was archived since, and deletions show only at the next
  snapshot. So it is an upper bound, and the gate pauses a group rather too
  early than too late, with two exceptions, both until a later snapshot:
  - **Moves.** After a user or account moves to another group (or the
    first user adopts the accounts without an owner), the moved bytes still
    count for the old group and not yet for the new one, until a snapshot
    taken after the move (the one the move requests, usually within
    minutes; at the latest the hourly one). Meanwhile the new group can go
    past its quota by up to the moved bytes, and the old group can stay
    paused by bytes it no longer holds.
  - **A deletion race.** A message whose only other copy in the group is
    deleted while it is being added is missing from the figure: one message
    per such race, a few at most.
- **Before the first snapshot** after the upgrade (the background jobs of
  `serve` or `worker` take it soon after their start), only the instance
  quota and the disk reserve apply.
- **After a purge or a deletion run**, a paused group resumes once the
  snapshot the run requests has counted the freed bytes.

### Costs

Measured on PostgreSQL 16 with the client pinned to 2 cores: the
statement that reads the figures takes about 1 ms with 20 groups and 2,000
group deltas not folded yet, and about 6 ms with 200 groups and 20,000 (more
than a busy instance writes between two folds), once per process every 10
seconds. A transition costs one short transaction of a few milliseconds,
only when a state changes. The check before each message or recipient is a
lookup in memory (about 0.2 µs, no allocation), the same for every group;
at most once per 10 seconds per process the first check after that time
does the read itself.
The gate keeps about 100 bytes per group in memory.

## IMAP limits

Syncs, fills and login checks talk to IMAP servers that the archive does
not control. A server that stops answering, sends without end, or offers
a folder far larger than any real one must not hold the web server's only
sync worker, use up its memory or keep a core busy. These limits apply;
none of them is reached by a normal mailbox.

### Deadlines

| What | Limit | When it is reached |
|---|---|---|
| Connection setup (TCP, TLS, greeting, STARTTLS) | 30 s | The run fails (`connect` or `timeout`). |
| Server silent while a command runs | 2 min, `ARCHIVUM_IMAP_IDLE_TIMEOUT` | The connection is closed and the folder fails; the next folder gets a new connection. The error names the command and the setting. Between commands no deadline applies, so slow database work never breaks a connection. |
| LOGOUT | 5 s | The connection is closed anyway. |
| A background sync of one account, or a run of a fill | 60 min (the web server; `./archivum sync` and `./archivum fill` have none) | What was committed stays. If the run committed messages, it ends `partial` and the account is queued again behind the accounts waiting; a fill stays running and is queued again behind the other fills. Without progress the run fails and counts as a failure for [alerts](#monitoring-and-alerts). |
| A login check (adding or changing an account, a fill's folder list) | 60 s in all | The check fails. |

### Sizes and counts

| What | Limit | When it is reached |
|---|---|---|
| Data the client did not ask for, per connection | 64 KiB at the start, at most 256 KiB; each command adds 16 KiB, each response the archive uses 512 B plus its size, each byte of a message body 1¼ B | The connection is closed (`unrequested data`). A real server stays far below it. Before a body fetch the archive asks for the folder's newest UID and sends no fetch when nothing is new, so the one message a server returns for an empty `UID FETCH n:*` is never downloaded. Only if the newest messages of a folder are deleted on the server in the moment between those two commands can that message still exceed the budget; the folder then fails once and syncs in the next run. |
| Read by one login check | 16 MiB, or 1.1 KiB per folder of `ARCHIVUM_IMAP_MAX_FOLDERS` if that is more | The check fails. |
| Folders of one account | 10,000, `ARCHIVUM_IMAP_MAX_FOLDERS` | The whole sync, fill or login check fails; the error names the setting. |
| Length of a folder name | 1,024 bytes | As above. |
| Flags of one message | 1,000 | The folder fails. |
| Messages a FETCH may answer | the folder's message count at the start + 1,000 | The folder fails. |
| A message | 256 MiB, as for imports | See [A message over 256 MiB](#a-message-over-256-mib). The size is checked before anything is downloaded. |
| Header of one message in a fill's listing | 128 KiB | The folder fails. |
| Messages a reconcile compares | 2,000,000 per folder, `ARCHIVUM_RECONCILE_MAX_MESSAGES` | The folder is not reconciled; its sync ends `partial`, and the error names the setting. |
| Distinct flag combinations in one reconcile | 4 MiB, counting each combination's bytes plus 88 B for its entry in memory | The folder is not reconciled; real folders have a few hundred. |
| Messages a fill lists of one folder per pass | 500,000, `ARCHIVUM_FILL_MAX_FOLDER_MESSAGES` | The folder fails; the error names the setting. |
| Message-IDs kept in that listing | 96 bytes per message of the fill limit in all (48 MiB at the default) | As above. A single Message-ID over 998 bytes is not kept: that message counts as one without a Message-ID, so it is imported, never left out as journaled. |
| New connections after a broken one, per run | 5 | The remaining folders wait for the next run; in a sync they count as failed for the [alerts](./syncing.md#alerts). The run is `partial` if earlier folders synced, otherwise `failed`. |

When a cap is reached in a folder, the connection is closed; the next
folder gets a new connection, so one bad folder does not fail the folders
after it.

### Login checks

Adding or changing an account, a fill's folders, starting, switching on or
resuming a fill, and an account's folder list from the server each check the
login first. Besides the minute and the read limit above:

| What | Limit | When it is reached |
|---|---|---|
| Checks per user | 20 in 10 minutes | `429` with `Retry-After`; no connection is made. |
| Checks per client address (IPv6: per `/64`) | 60 in 10 minutes | As above. |
| Failed logins per IMAP server, port and user name | 10 in 10 minutes, whoever makes them; every failure after the login was sent counts. The folder list of a saved account does not count. Kept per spelling: case, a trailing dot and the forms of one IP address count as one, but a DNS alias or another address of the same server counts separately (the limits per user and per address still apply). | As above, until the 10 minutes have passed. |
| Checks at a time | 2 in all, 1 per user | A check waits for its turn up to 15 seconds, then `429` with `Retry-After: 15`. |

These limits are fixed: the server keeps them in memory, and a restart
resets them.

### Error messages

Errors from an IMAP server or the network are shown, stored and sent in
[alerts](#monitoring-and-alerts) as a fixed sentence of their category,
after the folder they occurred in. The folder name comes from the server,
so a hostile server can still put text into a run error and an alert
through it. The server's own answer and the network's error text, which can
name addresses and certificates, go only to the server log
(`docker compose logs web`, the lines `sync failed`, `folder sync failed`,
`fill of a folder failed`, `fill cannot connect`, `fill ended`,
`fill run ended` and `imap login check failed`). The internal address of a
blocked server is the exception.

| Category | Sentence | Code of a login check |
|---|---|---|
| The server cannot be reached (DNS, connection refused) | cannot connect to the IMAP server | `imap_connect` |
| TLS handshake or certificate | the secure connection to the IMAP server failed | `imap_tls` |
| The server refused the login | the IMAP server refused the login | `imap_login` |
| No answer in time: the idle deadline, a login check's minute | the IMAP server did not answer in time (during COMMAND) | `imap_timeout` |
| The server refused another command (NO or BAD) | the IMAP server refused a command | `imap_server` |
| An answer that cannot be read | the IMAP server sent an answer that cannot be read | `imap_protocol` |
| A limit above was reached | the IMAP server exceeded a limit (WHAT: N) | `imap_limit` |
| The server has an internal address that is not allowed | the IMAP server has an internal address (ADDRESS); to allow it, add it to `ARCHIVUM_IMAP_ALLOWED_NETWORKS` | `imap_blocked` |

A limit an operator can raise is followed by the setting, as in "…; raise
`ARCHIVUM_IMAP_MAX_FOLDERS`". The web UI shows a login check's error in
the user's language. Run errors stored before 1.5.3 keep their old text until
the account's or fill's next run replaces them.

### A message over 256 MiB

Each sync stops that folder right before the message: messages with a
higher UID in that folder are not archived until the message is deleted or
moved on the server. Other folders sync as usual. The run ends `partial`
with the error "a message (UID n) is larger than 256 MiB; later messages in
this folder are not archived until it is removed from the server", and it
counts as a **failure** for [alerts](#monitoring-and-alerts): after
`ARCHIVUM_ALERT_AFTER_FAILURES` such runs the "failing" alert names the
folder, and "recovered" follows once the message is gone. `/healthz/sync`
shows the account as failing meanwhile, since it is not fully archived. A
recurring fill holds such a message the same way.

### Settings and their memory

The four settings are read at start and refused outside their range. Their
defaults fit the [4 GB budget](#hardware-and-budgets): with every IMAP limit
reached at once (one sync, one fill and two login checks), the IMAP work
needs about 280 MiB of live heap, about 560 MiB with the garbage
collector's headroom, of the web server's 768 MiB. A real mailbox stays far
below that, under 30 MiB.

| Setting | Default | Range | Memory for raising it (with the garbage collector's headroom) |
|---|---|---|---|
| `ARCHIVUM_FILL_MAX_FOLDER_MESSAGES` | 500,000 | 10,000 to 10,000,000 | about 42 MiB per 100,000 messages |
| `ARCHIVUM_RECONCILE_MAX_MESSAGES` | 2,000,000 | 10,000 to 20,000,000 | about 9 MiB per 100,000 messages |
| `ARCHIVUM_IMAP_MAX_FOLDERS` | 10,000 | 100 to 200,000 | up to about 13 MiB per 1,000 folders (folder names of 1,024 bytes; real ones need a quarter of that) |
| `ARCHIVUM_IMAP_IDLE_TIMEOUT` | 2m | 30s to 30m | none; a silent server holds the sync worker longer |

**Raise the web server's memory with them.** The web server sets no memory
limit by default; on a 4 GB host a raised limit takes its memory from the
page cache. A host that sets one (see [Hardware and budgets](#hardware-and-budgets))
adds the cost above to both `mem_limit` and `GOMEMLIMIT`. Set them in `.env`
and restart with `docker compose up -d web`; Compose passes them to the web
server and to `./archivum`.

### CPU

Data that no code of the archive uses is bounded by the limits above. In
the worst case a misbehaving server costs **about 40 to 95 seconds of CPU per
background run**, on one core and only during that account's turn, plus
512 B per used response, which is far less than storing the message. A
login check costs **about 1 to 2 seconds** of CPU at most; with
`ARCHIVUM_IMAP_MAX_FOLDERS` raised, about 0.1 s per 1,000 folders of the
limit more.

## SMTP journaling

The SMTP server receives the copies of [journaling](./journaling.md). On a
hosted instance, customers' mail servers connect over the internet and log
in with an [SMTP secret](../reference/cli.md#smtp-secrets)
(`ARCHIVUM_SMTP_AUTH=required`, the default); see
[The SMTP server](../reference/security.md#the-smtp-server) for what protects
the port.

### The hosted SMTP port

```sh
ARCHIVUM_SMTP_LISTEN=:2525
ARCHIVUM_SMTP_HOSTNAME=archive.customer.example
ARCHIVUM_SMTP_TLS_CERT=/tls/fullchain.pem
ARCHIVUM_SMTP_TLS_KEY=/tls/privkey.pem
SMTP_BIND=0.0.0.0
SMTP_PORT=587
COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml
```

The log shows `smtp on` with `auth=required`, the certificate's
`cert_not_after` and `max_conns_per_addr`.

- **Port 587.** Many networks block outgoing connections to port 25, but not
  to 587. The archive speaks plain SMTP with `STARTTLS` there; implicit TLS
  (port 465) is not offered.
- **The real client address.** The failed-login limit and the cap per
  address count the address the connection comes from. Publish the port
  directly: Docker with `"userland-proxy": false` in the daemon's
  `/etc/docker/daemon.json` (otherwise, for example, IPv6 clients reach an
  IPv4-only container network through a proxy and all share its address),
  or host networking, or a TCP proxy that does not translate addresses. A
  load balancer that does translate them puts every customer behind one
  address, and one scanner then blocks them all. The PROXY protocol is not
  supported.
- **Connections.** At most 16 at once, at most 8 per client address
  (`ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR`), and 60 seconds to log in. A
  customer's Postfix with one transport per smtp account and `maxproc` 2
  ([Log in with an SMTP secret](./journaling.md#log-in-with-an-smtp-secret))
  opens up to 2 connections per account: raise the cap for a customer with
  more than 4 smtp accounts behind one address. When all 16 are in use, a
  new connection takes the place of one that has not logged in: the oldest
  from the address that has the most of them. So a few addresses cannot
  block the port. This does not keep out someone who opens connections very
  quickly from many addresses; logins can then be interrupted. An allowlist
  prevents that. The customers' mail servers themselves can also interrupt
  logins, when more of them keep logging in at once than there are free connections: then no
  login finishes until fewer arrive. The mail servers retry later, so the
  copies wait in their queue but are not lost. Journal reports from
  `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` are not affected. With an allowlist no
  connection is closed for this; more get `421`.
- **Failed logins** are logged as `smtp auth failed` with the client address
  and a reason; 20 within 15 minutes block that address for 15 minutes
  (`smtp auth blocked`). A customer whose mail server logs in with an old or
  wrong secret sees its copies wait in the queue: Postfix keeps them after a
  `535` (`smtp_sasl_auth_soft_bounce`, on by default).
- **Refusals before a login cost little:** after 3 refused logins or `MAIL`
  commands on one connection the archive answers the third and closes it
  (`smtp connection closed`), so a client cannot fill the log by sending
  refused commands back to back.
- **Log rotation.** A public port is scanned all the time, and every
  scanner leaves a few lines. Docker's default `json-file` log driver does
  not rotate: give the daemon a limit in `/etc/docker/daemon.json`, for
  example `{"log-driver": "local"}` (keeps at most 100 MB per container) or
  `{"log-opts": {"max-size": "20m", "max-file": "5"}}`, then restart Docker
  and recreate the containers (`docker compose up -d --force-recreate`).
  Keep the logs on a disk where a full log cannot stop PostgreSQL.

#### Exchange Online on port 25

Exchange Online cannot log in, and its connectors deliver to port 25 only.
For instances with Microsoft 365 customers, turn on its journal path and
publish port 25 as well:

```sh
ARCHIVUM_SMTP_MICROSOFT_NETWORKS=builtin
ARCHIVUM_SMTP_MAX_SIZE=64M
COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml:docker-compose.smtp25.yml
```

`smtp on` then shows `microsoft_networks` with the number of ranges. A
client in those ranges may hand over mail without a login, over TLS only,
and only to a journal address of an smtp account
([`account smtp-secret --journal-address`](../reference/cli.md#smtp-secrets));
every other client, and every other address, still needs a login. See
[The SMTP server](../reference/security.md#the-smtp-server), and
[Exchange Online](./journaling.md#exchange-online) in the journaling guide
for the account's journal address and the tenant's side.

- **Port 25.** `docker-compose.smtp25.yml` publishes the same SMTP server on
  port 25 of `SMTP_BIND`, next to `SMTP_PORT`. Use it with every command that
  starts the web server, as `docker-compose.smtp.yml`.
- **The host name.** A journal address is `journal-…@` and
  `ARCHIVUM_SMTP_HOSTNAME`, the name in the certificate: Exchange
  Online's connector checks it (`DomainValidation`). Unset, the server logs
  `smtp hostname not set` at start, and the web UI and the command line show
  the address without a host name, with a note to set the variable.
- **The ranges.** `builtin` is Microsoft's Worldwide (+GCC) list of Exchange
  Online sending ranges, row 10 of
  [Microsoft 365 URLs and IP address ranges](https://learn.microsoft.com/en-us/microsoft-365/enterprise/urls-and-ip-address-ranges),
  built into each release (`internal/smtpd/microsoft.go` names the date it
  was read). Microsoft publishes new addresses 30 days before they are used,
  in that page's change log (RSS) and its web service; each release is
  compared with it. For another Microsoft cloud (GCC High, DoD, 21Vianet),
  give its own ranges from its own page instead, comma-separated:
  `ARCHIVUM_SMTP_MICROSOFT_NETWORKS=23.103.191.0/24,…`. Every Exchange
  Online tenant sends from these ranges: they say that the mail comes from
  Exchange Online, not from which customer; the journal address says which
  account it is for. An Exchange Server on premises delivers the same way
  from its own address: list that address in
  `ARCHIVUM_SMTP_MICROSOFT_NETWORKS`, see
  [Exchange Server (on premises)](./journaling.md#exchange-server-on-premises).
- **The allowlist** still applies. With `ARCHIVUM_SMTP_ALLOWED_NETWORKS`
  set, add the ranges to it, or Exchange Online gets `554`: the server logs
  `smtp microsoft networks not covered by the allowlist` at start with the
  ranges it misses.
- **Connections.** Exchange Online delivers every tenant's reports from a
  few shared addresses, and the cap of 8 connections per address applies to
  them too: more get `421`, which Exchange Online retries. With many
  Exchange Online tenants, raise `ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR`.
- **Message size.** Exchange Online encodes mail that leaves Microsoft (about
  a third larger) and the report adds its own part: set
  `ARCHIVUM_SMTP_MAX_SIZE` to at least the tenant's largest message ×
  1.37 plus 1 MiB (`64M` for the tenant default of 36 MB, `210M` for 150 MB).
- **Refusals.** An unknown, revoked or expired journal address, and an
  address that starts with `journal-` but is not one, get `550`; Exchange
  Online then sends the report to the tenant's alternate journaling mailbox
  at once. These are logged as `smtp journal address refused` with a reason,
  the client address and, where known, the address's ID and hint, never the
  address, at most once a minute per reason with the count of those not
  logged (`not_logged`). They are not counted against the client address:
  Microsoft's addresses are shared by every tenant. A deferral (`451`,
  `452`) is retried by Exchange Online for 24 hours only; after that the
  report also goes to the alternate journaling mailbox.
- **What is stored.** The message attached to the report, byte for byte,
  with the report's sender and recipients as its envelope (at most 10 000;
  `smtp journal report recipients left out` names how many more there
  were). An address in the report that is not valid UTF-8 is left out of
  the envelope. A message to a journal address that is not a journal report is
  stored as it arrived, with no envelope recipients
  (`smtp journal report not recognized, stored as received`).

### SMTP certificate

The SMTP server uses a certificate the operator provides, as PEM files, for
the name in `ARCHIVUM_SMTP_HOSTNAME`; there is no ACME client in the
archive. Customers' mail servers verify it, so it must come from a public CA
(Let's Encrypt with certbot or lego, or a copy of the one Caddy gets for the
same name).

- **Compose mounts it** from `SMTP_TLS_DIR` (default `./tls`) as `/tls` with
  `docker-compose.smtp.yml`. Every command that starts or updates the web
  server needs both files: `docker compose -f docker-compose.yml -f
  docker-compose.smtp.yml up -d web`, or once
  `COMPOSE_FILE=docker-compose.yml:docker-compose.smtp.yml` in `.env`, which
  `docker compose` and `./archivum` read. The file is separate so that an instance
  without SMTP needs no `./tls`, and Docker never creates a missing directory
  as root.
- **The key** must be readable by the container user (UID 65532) and by
  nobody else: `chown 65532 tls/privkey.pem && chmod 0400 tls/privkey.pem`.
  A key every user of the machine can read is logged as a warning.
- **Renewal without a restart.** When a client connects, the server looks at
  the two files at most once a minute and loads them again when one has
  changed (`smtp certificate reloaded`). Copy the renewed files in with a
  deploy hook; mounting certbot's `live/` directory alone does not work,
  because its files are links into `archive/`. For certbot:

  ```sh
  #!/bin/sh
  # /etc/letsencrypt/renewal-hooks/deploy/archivum-smtp
  set -eu
  dir=/srv/archivum/tls
  install -m 0644 "$RENEWED_LINEAGE/fullchain.pem" "$dir/fullchain.pem.new"
  install -m 0400 -o 65532 "$RENEWED_LINEAGE/privkey.pem" "$dir/privkey.pem.new"
  mv "$dir/fullchain.pem.new" "$dir/fullchain.pem"
  mv "$dir/privkey.pem.new" "$dir/privkey.pem"
  ```

  A pair that does not load, such as a certificate and a key that do not
  match yet, leaves the current one in use; the error is logged once and the
  pair is tried again at the next check.
- **Expiry.** From 14 days before the certificate expires, the log warns at
  start and then at most once a day while mail servers connect (the check
  runs on connections; `smtp certificate expires soon`); an expired
  certificate is logged as an error the same way. The web server keeps
  running, but mail servers that verify the certificate no longer log in and
  queue the copies.

## Sign-in with Microsoft and Google

Mailboxes at Microsoft (Microsoft 365, Outlook.com) and Google (Gmail,
Workspace) [sign in with their provider](./accounts.md#sign-in-with-microsoft-or-google)
instead of a password. For that, the operator registers one app per
provider for the instance and puts its client ID and secret into `.env`
([configuration](../reference/configuration.md#sign-in-with-microsoft-and-google));
`ARCHIVUM_PUBLIC_URL` must be set. Both registrations need the
**redirect URI**: the public URL plus `/oauth/callback`, for example
`https://archive.example.com/oauth/callback`, exactly, with no trailing
slash (admins also find it as `oauthRedirectUri` in `GET /api/accounts`).
Use separate apps for a test instance. After changing the variables,
restart the web server and run the `./archivum` commands with the same `.env`.

### Microsoft Entra

1. In the [Microsoft Entra admin center](https://entra.microsoft.com), **App
   registrations** → **New registration**. For mailboxes of any organization
   and personal accounts (Outlook.com), choose *Accounts in any
   organizational directory and personal Microsoft accounts* and keep
   `ARCHIVUM_OAUTH_MICROSOFT_TENANT` at `common`. For one organization
   only, choose the single tenant and set the variable to its tenant ID
   (`organizations` or `consumers` restrict it to work or to personal
   accounts).
2. Redirect URI: platform **Web**, the redirect URI above.
3. **API permissions** → **Add a permission**, delegated permissions:
   `IMAP.AccessAsUser.All` (Office 365 Exchange Online, also listed under
   Microsoft Graph), and `openid`, `profile`, `email` and `offline_access`
   (Microsoft Graph). `profile` is needed: without it Microsoft leaves the
   account's object ID (`oid`) and `preferred_username` out of the sign-in,
   and the archive cannot tell the mailbox; `offline_access` gives the
   refresh token.
4. **Certificates & secrets** → **New client secret**. Its **value** goes into
   `ARCHIVUM_OAUTH_MICROSOFT_CLIENT_SECRET`, the **Application (client)
   ID** of the overview into `ARCHIVUM_OAUTH_MICROSOFT_CLIENT_ID`. A
   client secret expires (at most after 24 months): replace it before, or
   every sync of a Microsoft account fails with "sign-in with Microsoft is not
   set up correctly on this server".
5. **Admin consent.** Many Microsoft 365 tenants let users consent to an app
   only if it is from a verified publisher, or not at all. An admin of such a
   tenant grants consent once for all its users: in their own tenant under
   **Enterprise applications** after a first sign-in, or with
   `https://login.microsoftonline.com/<tenant>/adminconsent?client_id=<client ID>`.
   An app used by other organizations needs publisher verification
   (a Microsoft partner account), or most tenants refuse it.
6. **IMAP per mailbox.** Exchange Online can turn IMAP off for a mailbox or
   the whole tenant. An admin turns it on in the Microsoft 365 admin center
   (the user → **Mail** → **Manage email apps** → **IMAP**) or with
   `Set-CASMailbox -Identity <address> -ImapEnabled $true`. Without it the
   sign-in works, but the login to IMAP fails ("IMAP may be off for this
   mailbox or blocked by the tenant").

### Google Cloud

1. In the [Google Cloud console](https://console.cloud.google.com), create a
   project, then **Google Auth Platform** (*APIs & Services* → *OAuth consent
   screen*). Audience: **External** for any Google account, Gmail included;
   **Internal** only lets users of your own Google Workspace organization
   sign in and needs no verification, so it fits only an instance for that
   one organization.
2. **Data access**: add the scopes `openid`, `email` and
   `https://mail.google.com/` (full mail access, a *restricted* scope; IMAP
   needs it).
3. **Clients** → **Create client**, type **Web application**, with the
   redirect URI above under *Authorized redirect URIs*. The client ID goes
   into `ARCHIVUM_OAUTH_GOOGLE_CLIENT_ID`, the secret into
   `ARCHIVUM_OAUTH_GOOGLE_CLIENT_SECRET`.
4. **Publishing status.** In **Testing**, only the test users you list can
   sign in, and Google ends their grants after 7 days: the accounts then show
   *Sign-in needed* every week. In **production**, an app with the restricted
   mail scope needs Google's verification and a yearly security assessment;
   until it is verified, users see a warning and the app is capped at 100
   users. An **Internal** app has neither limit.
5. **IMAP in Workspace.** A Workspace admin can turn IMAP off for the
   organization (Admin console → *Apps* → *Google Workspace* → *Gmail* →
   *End user access*); the login to IMAP then fails as above.

**One project for several instances.** Google revokes a grant for the
whole Google Cloud project, not per instance. When an account is removed
and no other account of the same instance signs in to the same Google
account, the instance revokes the grant, and every grant that Google account
gave to the project ends: also in another instance that uses the same
project, where the account then shows *Sign-in needed* until its owner
reconnects it. An instance cannot see the accounts of another. Give each
instance its own project to keep them apart, as for a test instance; an
operator who runs several instances on one verified project accepts that
removing an account in one of them can end the sign-in of the same Google
account in the others.

### When a provider refuses

When a provider no longer accepts an account's grant (the user changed the
password or removed the access, an admin blocked the app, a Google app in
testing let it expire), the account's syncs fail at once, without
connecting to the mail server, with "sign-in with Microsoft expired or was
revoked; reconnect the account". The user sees *Sign-in needed* from the
first refusal; the failed syncs count as usual, so after
`ARCHIVUM_ALERT_AFTER_FAILURES` of them (default 3) the account is
failing and the [alerts](#monitoring-and-alerts) go out, and the recovery
follows the first sync after its owner reconnects it. A problem of the
app itself (a wrong or expired client secret, a missing permission) fails
the syncs with "sign-in with Microsoft is not set up correctly on this
server" and marks no account; the server log names the provider's error
code.

## Monitoring and alerts

An account whose syncs fail (a changed password, a provider that blocks the
login, an expired app password, a [refused sign-in](#when-a-provider-refuses)
with Microsoft or Google) loses mail until someone notices. These things
make it visible:

- **The web UI** shows users a banner above the mail when one of their
  accounts keeps failing or has not synced for a while; see
  [Web UI](./web-ui.md#sync-problems).
- **An alert** through a webhook, set up by the operator: one message when an
  account's syncs keep failing, one when they work again. See
  [Syncing](./syncing.md#alerts) for what counts. The same goes for the runs of a
  [recurring fill](./journaling.md#keep-importing-recurring-fill) of an smtp
  account. Another alert reports mail deleted on the server in bulk; see
  [Reconcile](./syncing.md#alert-for-mail-deleted-on-the-server). Storage
  alerts report the quota state of the instance and of each customer
  group ([Storage alerts](#storage-alerts)). By default an alert names
  accounts, fills and groups by ID only ([Detail](#detail-ids-or-full)).
- **Alert mail** tells admins the same events by mail, with account,
  owner and group names; see [Email alerts](#email-alerts).
- **`/api/metrics`** gives admins and their monitoring the instance's
  figures in the Prometheus text format, IDs and counts only; see
  [Metrics](#metrics).
- **`/healthz`** answers `ok` once the web server is ready, and `503` with
  `{"status":"starting"}` while it starts (it waits for a running
  `./archivum migrate` or applies migrations): a monitor tells starting from down.
- **`/healthz/sync`** for a monitoring tool such as Uptime Kuma.
- **`/healthz/jobs`** says whether the [background jobs](#background-jobs)
  of new mail get done.

### Webhook alerts

Set the URL in `.env` and restart the web server
(`docker compose up -d web`). Alerts are sent by the web server, and at the
end of `./archivum sync`, so a cron setup without the web server gets them too,
storage alerts included: without the web server, the commands write the
storage transitions and `./archivum sync` sends them at its end (an import or a
fill run by hand leaves its transitions to the next `./archivum sync`).
Check the settings with:

```sh
./archivum notify test
```

It sends a test message, prints the HTTP status and exits non-zero if the
receiver refused it.

**ntfy** (app for Android and iOS, or self-hosted):

```sh
ARCHIVUM_NOTIFY_WEBHOOK_URL=https://ntfy.sh/archivum-k3v9q2x7w1
ARCHIVUM_NOTIFY_WEBHOOK_FORMAT=ntfy
```

Anyone who knows a topic on the public ntfy.sh server can read it. Alerts
carry IDs only by default, but they still tell when and how often syncs
fail. Use a long random topic, or better a protected topic with an access
token:

```sh
ARCHIVUM_NOTIFY_WEBHOOK_AUTHORIZATION=Bearer tk_...
```

A self-hosted ntfy on the LAN works too (`http://192.168.1.5:2586/alerts`);
plain `http` to another machine logs a warning at start, because the alert
and the token travel unencrypted.

**Gotify:** `https://gotify.example.org/message` with the format `json` and
`ARCHIVUM_NOTIFY_WEBHOOK_AUTHORIZATION=Bearer <app token>` (or
`?token=<app token>` in the URL).

**Slack, Mattermost, Discord:** create an incoming webhook and use its URL
with the format `json`. They show the `text` (Slack, Mattermost) or `content`
(Discord) field.

### Detail: ids or full

Webhook receivers are often services of third parties (ntfy.sh, Slack,
Discord). So by default (`ARCHIVUM_NOTIFY_WEBHOOK_DETAIL=ids`) an alert
names accounts, fills and customer groups by their ID only: no account or
owner names, no IMAP user names (`mailbox`), no folder names and no error
texts, and `title` and `message` are fixed text with IDs, for example
"archivum: sync of account 3 keeps failing" and "Account 3 failed 3
syncs in a row since 2026-10-01 12:00 UTC.". The entries in `accounts` have
no `account`, `owner`, `lastError`, `mailbox`, `folders` or `moreFolders`
field. `./archivum status` shows which account an ID is, and `./archivum usage --json`
which account or group.

`ARCHIVUM_NOTIFY_WEBHOOK_DETAIL=full` adds the names, mailboxes, folder
names and the last error (up to 200 characters). That sends customer data
to the webhook's operator: use it only for a receiver you run yourself, for
example on a test instance. The examples below show `full`.

**How names and errors appear** (with `full`). Account and owner names, mailboxes, sync
errors and folder names come from users and mail servers, so alerts show
them as literal text, never as formatting, links or mentions:

- In `text` and `content` each of them is inline code, for example
  `` Account `work` (owner `anna`, ID 3) ``. A backtick in a name shows as
  `'`. In `text`, `&`, `<` and `>` are written as `&amp;`, `&lt;` and `&gt;`,
  which Slack shows as the characters; Mattermost shows them as written,
  inside the code. `content` carries `"allowed_mentions": {"parse": []}`, so
  Discord pings no one. A message that is too long for Discord (2,000
  characters) or for Mattermost (16,000 here) lists the first accounts and
  ends with "… and N more (see accounts)"; a single very long name is cut
  with "…". `accounts` always has all of them, unchanged.
- `title` and `message` (Gotify and generic receivers) and ntfy's message
  are plain text. The body carries
  `"extras": {"client::display": {"contentType": "text/plain"}}`, so Gotify
  never renders Markdown; ntfy gets no `Markdown` header. ntfy's `Title`
  header is always RFC 2047 encoded.
- Everywhere, line breaks, other control characters, the Unicode line and
  paragraph separators and the bidirectional controls in a name or error
  become a space, so a value cannot start a new line or reorder the text.

**Anything else:** the `json` format posts:

```json
{
  "id": "3-1759320000-failing",
  "event": "failing",
  "title": "archivum: sync of work keeps failing",
  "message": "Account \"work\" (owner anna, ID 3) failed 3 syncs in a row since 2026-10-01 12:00 UTC.\nLast error: …",
  "text": "…", "content": "…",
  "allowed_mentions": {"parse": []},
  "extras": {"client::display": {"contentType": "text/plain"}},
  "accounts": [{"id": "3-1759320000-failing", "event": "failing", "accountId": 3, "account": "work",
                "owner": "anna", "failureStreak": 3, "failingSince": "2026-10-01T12:00:00Z", "lastError": "…"}]
}
```

`event` is `failing`, `recovered`, `mixed` (alerts and recoveries in one
message), `gone` (mail deleted on the server), `storage` or `test`.

A [recurring fill](./journaling.md#keep-importing-recurring-fill) whose runs
keep failing, for example because the mailbox's password changed, is
announced the same way, after `ARCHIVUM_ALERT_AFTER_FAILURES` failed
runs, and again when a run succeeds. Its entry names the smtp account and
adds `fillId` and `mailbox`, the IMAP user name it imports from:

```json
{
  "id": "fill-7-1759320000-failing",
  "event": "failing",
  "title": "archivum: import of ak@example.com into journal keeps failing",
  "message": "Import of ak@example.com into account \"journal\" (owner anna, fill 7) failed 3 runs in a row since 2026-10-01 12:00 UTC.\nLast error: …",
  "text": "…", "content": "…",
  "accounts": [{"id": "fill-7-1759320000-failing", "event": "failing", "accountId": 4, "account": "journal",
                "owner": "anna", "failureStreak": 3, "failingSince": "2026-10-01T12:00:00Z", "lastError": "…",
                "fillId": 7, "mailbox": "ak@example.com"}]
}
```

Its recovery has the title "archivum: ak@example.com imports into
journal again". Syncs and fills never share a message.

A `gone` message looks like this:

```json
{
  "id": "gone-812",
  "event": "gone",
  "title": "archivum: 1,234 messages deleted on the server (personal)",
  "message": "Account \"personal\" (owner anna, ID 3): 1,234 of 5,000 messages are no longer on the server. They stay in the archive.\nFolders: INBOX 1,200, Archive 34.",
  "text": "…", "content": "…",
  "accounts": [{"id": "gone-812", "event": "gone", "accountId": 3, "account": "personal", "owner": "anna",
                "failureStreak": 0, "failingSince": null, "lost": 1234, "presentBefore": 5000,
                "folders": [{"name": "INBOX", "lost": 1200}, {"name": "Archive", "lost": 34}]}]
}
```

Its `id` names the sync run that found the loss. `folders` lists at most 20
folders, most first; `moreFolders` counts the rest. With ntfy it has the
priority `high` and the tag `wastebasket`. Sync alerts and `gone` alerts
never share a message. Several accounts that change at the same time go into
one message (up to 50 per request). The `id` is also sent as the
`X-Archivum-Id` header, and with the same value as `X-Keepia-Archive-Id`
and `X-Mail-Archive-Id`, its old names, which are deprecated and sent until
2.0: match on the new one. The `User-Agent` is
`archivum keepia-archive mail-archive`, so a filter on an old token keeps
matching until 2.0.

### Storage alerts

When the quota state of the instance or of a customer group changes
(`ok`, `warn`, `full`, `overflow`, and `disk_low` for the instance), one
`storage` message is sent per change, in both detail modes with IDs and
figures only:

```json
{
  "id": "storage:4:2",
  "event": "storage",
  "title": "archivum: storage of group 4 at 82% of 50.0 GiB",
  "message": "Storage of group 4: warn since 2026-10-01 12:00 UTC, 41.0 GiB used of 50.0 GiB (82%).",
  "text": "…", "content": "…",
  "accounts": [],
  "storage": [{"id": "storage:4:2", "event": "storage", "level": "warn", "scope": "group", "groupId": 4,
               "usedBytes": 44023414784, "quotaBytes": 53687091200, "percent": 82, "since": "2026-10-01T12:00:00Z"}]
}
```

`scope` is `instance` (then `groupId` is `null`) or `group`. `usedBytes` is
the scope's message bytes after deduplication when the alert is sent;
`quotaBytes` and `percent` are `null` without a quota. The `id` names the
scope (`instance` or the group ID) and counts its changes, so `warn`, `ok`
and `warn` again are three messages with three IDs. Changes that follow
each other faster than they can be sent go out once, with the latest
state. A group that is deleted takes its pending alert with it. With ntfy a
level other than `ok` has the priority `high` and the tag `warning`.
`./archivum usage --json` shows which group an ID is. The process that writes the
states (`serve`, or without it `./archivum sync`, `./archivum import` and
`./archivum account fill`; see [Which process writes the states](#how-exact-the-limits-are))
writes the transitions; `serve` sends their alerts at once, and without it
`./archivum sync` sends them at its end. While every state stays `ok`, no storage
alert is sent.

Alerts are delivered **at least once**: if the server stops right after the
receiver accepted a message, it is sent again with the same `id`. ntfy,
Gotify and Slack do not drop such repeats; a receiver of your own can use
the `id`. A receiver that is down is retried after 30 seconds, then with
growing pauses up to an hour, and given up after 24 hours (logged as
`notification given up`; a `gone` alert 24 hours after its run). An answer
like `400` or `404` usually means a wrong URL, token or format: it is logged
as an error and retried hourly. Redirects are not followed.

The log records each alert (`alert sent`, `recovery sent`, `loss alert sent`)
with the account and its owner, also with the detail `ids`: logs are
customer data ([Security](../reference/security.md#operator-admin-and-customer-groups)).
`storage alert sent` names the scope by ID. The log never contains the
webhook URL, the authorization or the message; failed attempts name only
the scheme and host.

### Email alerts

[Alert mail](./email-alerts.md) goes to the admins who set and confirmed an
address in their profile, for the same events as the webhook (failing and
recovered syncs and recurring fills, mail deleted on the server, storage
transitions of the instance and each group, `disk_low`). Set the relay in
`.env` ([Configuration](../reference/configuration.md)) and restart the web
server (`docker compose up -d web`):

```sh
ARCHIVUM_MAIL_URL=smtps://alerts@relay.example.com:465
ARCHIVUM_MAIL_PASSWORD_FILE=/secret-key/mail.password
ARCHIVUM_MAIL_FROM=archivum <archive@example.com>
```

**The relay** must offer TLS: `smtps://` (TLS from the start, port 465) or
`smtp://` with STARTTLS (port 587). A relay without STARTTLS is refused,
and its certificate must verify against the system's roots: nothing is
ever sent in the clear. With a user in the URL the archive logs in with
AUTH PLAIN, the password read from `ARCHIVUM_MAIL_PASSWORD_FILE` (a
file only its owner may read, outside the data directory). The relay must
accept `ARCHIVUM_MAIL_FROM` as sender and deliver to the admins'
addresses; a mail provider's submission account or a transactional mail
service will do. Check it with:

```sh
./archivum notify mail-test --to you@example.com
```

It sends one test mail, prints the relay's reply code (`SMTP 250 2.0.0`)
and exits non-zero if the relay refused it; the code tells why (for example
`535 5.7.8` for a wrong login, `550 5.1.1` for an unknown recipient).

**Delivery.** Each time the notifier has handled the webhook (see
[Webhook alerts](#webhook-alerts)), also when its request failed or
without a webhook, it queues one `notify_mail` job per admin with a
confirmed address who is not locked for every transition not mailed yet,
once per transition. Mail keeps its own record of what it announced, apart
from the webhook's: a webhook that fails, waits for its retry or is
retried neither holds a mail back nor adds one. The jobs run in the process
that runs the notifier, one at a time, apart from the
[background jobs](#background-jobs) and `ARCHIVUM_JOB_WORKERS`: in the
web server, and without it at the end of `./archivum sync` (for up to 2.5
minutes; what is left waits for the next `./archivum sync` or the web server).
The worker service sends no alert mail and needs no relay password.
`./archivum status` shows the queue as `notify_mail` in its jobs line.

**Turning it on.** The first round after `ARCHIVUM_MAIL_URL` is set
(or after the migration was rolled back and run again) mails the current
state once: accounts and recurring fills that keep failing, the instance
and groups whose storage is not at `ok`, with their state, and mail deleted
on the server within the last 24 hours, also what the webhook already
announced. Nothing at `ok` is announced. While no admin has a confirmed
address, each round records what it would have mailed without sending
anything, so an admin who confirms an address later gets only the changes
after that.

Each mail is built when it is sent: the recipient must still be an admin,
not locked, with a confirmed address, and the mail goes to the address
confirmed then; otherwise nothing is sent (`recipient_gone` in the job).
A delivery may take 15 seconds to connect, 30 seconds per SMTP command and
2 minutes in all. A `4xx` reply, a timeout or a network error is retried
after a minute, then with growing pauses up to an hour, 10 attempts in
all. A `5.1.x` reply to the recipient (unknown mailbox or bad address)
marks the admin's address unconfirmed and shows them a banner; any other
`5xx` gives the mail up and keeps the address. `./archivum jobs retry
notify_mail` queues given-up mails again.

**Logs** record `alert mail sent` with the event ID and the user ID, and
failures with the relay's reply code only (`smtp 451 4.3.0`): never the
address, the reply's text or the password.

**Privacy.** A mail names accounts, their owners and customer groups, and
links to the web UI; never error texts, IMAP user names, folders, server
names or anything from the mail itself. The relay, and the admins'
mailboxes, process those names: for a hosted instance that is a point of
the data processing agreement, like the logs (see
[Security](../reference/security.md#alert-mail)).

### Metrics

`GET /api/metrics` gives the instance's figures in the Prometheus text
format (0.0.4) for a monitoring system. Only admins read it: with their
session, or with an API key with the scope `metrics`, which only an admin
can create (Profile → API keys, with the password and a 2FA code, like
every key) and which has no other scope. Such a key opens no other route,
and a key with other scopes gets `403` here. The owner's role and lock are
checked on every request: a key of an admin who is demoted gets `403`, of
one who is locked `401`. Revoke it in the profile like any key.

A Prometheus scrape job:

```yaml
scrape_configs:
  - job_name: archivum
    scheme: https
    metrics_path: /api/metrics
    authorization:
      credentials_file: /etc/prometheus/archivum.key   # the ma_… key
    static_configs:
      - targets: ["archive.example.org"]
```

The answer is cached for 15 seconds, so a shorter scrape interval adds
nothing. It holds IDs, counts, times and fixed values only, never a name,
host, IMAP user name, address, folder, subject or error text, because
scrapes often end in monitoring services of third parties:

| Metric | Labels | Meaning |
|---|---|---|
| `archivum_build_info` | `version` | Always 1. |
| `archivum_schema_version`, `archivum_schema_latest_version`, `archivum_migrations_pending` | | The database's migration, this binary's newest, and how many are not applied. |
| `archivum_storage_messages`, `archivum_storage_bytes` | `scope` (`instance`, `group`, `ungrouped`), `group_id` | Unique messages and their bytes: exact for the instance, as of the last snapshot plus what was added since for a group, at the last snapshot for the accounts without a group. |
| `archivum_storage_quota_bytes` | `scope`, `group_id` | The quota; absent without one. |
| `archivum_storage_state` | `scope`, `group_id`, `state` | 1 for the current quota state, 0 for the others. |
| `archivum_storage_state_since_timestamp_seconds` | `scope`, `group_id` | Since when. |
| `archivum_storage_snapshot_timestamp_seconds`, `archivum_storage_counter_drift_bytes` | | The last usage snapshot and its check of the counters (0 is right). |
| `archivum_account_messages`, `archivum_account_bytes` | `account_id`, `group_id`, `kind` | Per account that is not removed, at the last snapshot. A message in several accounts counts in each. |
| `archivum_account_enabled` | `account_id` | 1 when enabled. |
| `archivum_account_health` | `account_id`, `health` (`ok`, `failing`, `stale`) | 1 for the current health, as in `/healthz/sync`. |
| `archivum_account_last_success_timestamp_seconds` | `account_id` | The last successful sync of an IMAP account. |
| `archivum_disk_free_bytes`, `archivum_disk_total_bytes` | | The data directory's file system. The PostgreSQL volume is not measured. |
| `archivum_database_bytes`, `archivum_database_relation_bytes` | `table` | The database and its largest tables, at the last snapshot. |
| `archivum_jobs` | `job_kind`, `state` (`queued`, `retrying`, `running`, `failed`) | Background jobs with work that is not done. |
| `archivum_job_oldest_due_seconds` | `job_kind` | How long the oldest due job has waited. |
| `archivum_users` | `kind` (`admin`, `member`, `auditor`), `state` (`active`, `locked`) | Users. |
| `archivum_encryption_state` | `state` (`off`, `on`, `encrypting`, `decrypting`, `rekeying`) | Encryption at rest: 1 for the current state. |
| `archivum_last_backup_timestamp_seconds` | | The newest `./archivum backup` in the audit log; 0 when none in the last 30 days. |
| `archivum_smtp_storage_deferrals_total` | | SMTP recipients deferred with `452` for storage since the start. |

Every metric is also written under its two old names, with
`keepia_archive_` (1.7 to 1.10) and `mail_archive_` (until 1.6) instead of
`archivum_` and the same samples, so that dashboards and alert rules of
older versions keep working; their `HELP` says `Deprecated, use
archivum_… (this name until 2.0)`. The old names go with 2.0: move queries
to the new names, for example `archivum_account_health` for
`keepia_archive_account_health` or `mail_archive_account_health`.

Exclusive bytes per account (what a purge would free) are computed across
customer groups and are not in the metrics; `./archivum usage` shows them. A
label value that does not match its fixed pattern is left out with its
sample, so a name can never end up in a label.

<a id="healthz-sync"></a>

### /healthz/sync

`GET /healthz/sync` needs no login and answers:

| Status | Body | Meaning |
|---|---|---|
| `200` | `{"status":"ok"}` | Every enabled account syncs, and every recurring fill runs. |
| `503` | `{"status":"degraded","failing":[3,7],"stale":[5],"paused":[9]}` | Account IDs whose last `ARCHIVUM_ALERT_AFTER_FAILURES` syncs failed, or that had no successful sync within two of their sync intervals (at least one plus an hour); see [Alerts](./syncing.md#alerts). In `paused`, enabled accounts whose syncs are paused because their group or the instance reached a [storage limit](#storage-and-quotas); they are never stale meanwhile. An smtp account is listed when one of its recurring fills fails, is stale or is paused the same way. An account is listed once: failing or stale before paused. Which limit was reached is not said. |
| `503` | `{"status":"unavailable"}` | The database cannot be reached. |

Disabled, removed and import accounts are left out, as are fills that were
stopped; with the schedule off (`ARCHIVUM_SYNC_INTERVAL=0`) nothing
counts as stale, nor does an account not on the schedule, or one that is
syncing or waiting in the queue, nor a recurring fill during a run or while
it waits for one. A running sync or fill counts from its start, and one the
web server has taken from the queue from then, also while it waits for a
verify or a deletion to finish: one that hangs, or waits behind a verify
that hangs, turns stale after the same time. A recurring fill counts as
stale from when it was switched on until its first successful run. The
answer is cached for 15 seconds. `./archivum status` shows each account's ID next
to its name, in `HEALTH` the same state, and in `FAILED` how many syncs in a
row failed.

The request must use an allowed host name (`ARCHIVUM_ALLOWED_HOSTS`),
like every request. For Uptime Kuma, add an HTTP monitor for
`http://localhost:8080/healthz/sync`, or from another machine with a host
name you allowed. With curl:

```sh
curl -fsS http://localhost:8080/healthz/sync || echo "archivum: syncs failing"
```

Do not use `/healthz/sync` as the container's healthcheck: Docker would
restart the web server whenever an IMAP account fails, which fixes nothing.
`/healthz` only says whether the server is up and is the right check there.

<a id="healthz-jobs"></a>

### /healthz/jobs

`GET /healthz/jobs` needs no login either and gives only a status, no counts:

| Status | Body | Meaning |
|---|---|---|
| `200` | `{"status":"ok"}` | Background work for new mail gets done. |
| `503` | `{"status":"degraded","stale":["attachment_text"]}` | Work for new mail of these job kinds has been due for more than 30 minutes: no worker runs (`WEB_JOB_WORKERS=0` without the worker service), or it hangs. |
| `503` | `{"status":"unavailable"}` | The database cannot be reached. |

Backfills of mail archived before (which may take days on a large archive),
OCR of scans (new ones too: they come before the backfill's, but wait
for the message being recognised, at most 20 minutes) and
failed jobs do not make it `degraded`; `./archivum status` and, for admins,
`GET /api/status` show them with counts. The answer is cached for 15
seconds. `/healthz` stays `ok` while the process runs.

## Logs

```sh
docker compose logs web --tail 100
```

Set `ARCHIVUM_LOG_LEVEL=debug` in `.env` for more detail.

Logs contain customer data: SMTP senders and recipients, account, user and
folder names, and the texts of server errors. On a hosted instance, treat
them like the archive: limit who reads them, keep them only as long as
needed, and cover both in the data processing agreement
([Security](../reference/security.md#operator-admin-and-customer-groups)).
