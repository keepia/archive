# Importing mail

Older mail often no longer lives on an IMAP server: Thunderbird's local
folders, Apple Mail exports, Google Takeout archives, a Maildir from a
previous server, or the `.eml` export of another archive such as
[piler](#from-piler). `import` stores it like a sync would, with the same
deduplication. Importing runs only on the command line: the operator imports
the files you hand over.

```sh
./archivum import old-laptop --from /import/thunderbird --format mbox
```

The mail goes into an **import account**, here `old-laptop`. It is created on
the first import and shows up in the web UI like any account, marked
*imported*. Import accounts have no server or password and are never synced;
to add more mail, run `import` again with the same name. They can be renamed,
handed to another user and removed like other accounts.

The mail of a journaled mailbox from before journaling can go into its smtp
account instead, next to what arrives over SMTP; see
[Into an smtp account](#into-an-smtp-account).

The web server never reads files from the disk, and the web UI has no
upload: agree with your operator how to hand the files over and which
account and folder they go into. The import is recorded in the
[audit log](./audit-log.md) as `data.import`.

## Where the files go

For the operator. With Docker Compose, put the files into `./import` next to
`docker-compose.yml` (or the directory `IMPORT_DIR` in `.env` names). The
container sees it read-only as `/import`, so `--from` starts with `/import/`.
On Linux the files must be readable by the container user, UID 65532:

```sh
mkdir -p import
cp -r ~/.thunderbird/xyz.default/Mail/Local\ Folders import/thunderbird
chmod -R a+rX import
```

Nothing is ever written into the source. Once the import is done, delete
`./import`.

## Sources

| `--format` | `--from` | Folders |
|---|---|---|
| `mbox` | One file, such as `Sent.mbox` or a Google Takeout `All mail Including Spam and Trash.mbox` | One folder, named after the file without `.mbox`. |
| `mbox` | An Apple Mail export (`Name.mbox` bundles, File, Export Mailbox) | One folder per bundle; nested bundles give `Parent/Child`. |
| `mbox` | Thunderbird's local folders (`Inbox`, `Inbox.sbd/Work`, …) | One folder per file: `Inbox`, `Inbox/Work`. Index files (`.msf`) are skipped. |
| `maildir` | A Maildir (with `cur` and `new`), for example from Dovecot | The Maildir itself is `INBOX`; Maildir++ subfolders `.Sent`, `.Archive.2024` become `Sent` and `Archive/2024`. |
| `eml` | A directory of `.eml` files, one message each, for example a [piler](#from-piler) export | One folder per directory that holds `.eml` files, named by its path: `2024/Q1`. Files directly in `--from` need `--folder`. |

`--folder NAME` names the folder of a single-folder source, or puts the
folders of a larger source under `NAME/`. `--dry-run` lists the folders and
how many messages each has, without storing anything:

```sh
./archivum import old-laptop --from /import/thunderbird --format mbox --dry-run
```

Read and other marks are kept where the source has them: the `Status` and
`X-Status` headers in mbox files, the `:2,` part of Maildir file names. The
date shown in the archive is the date of the `From ` line in an mbox file,
the file date in a Maildir, and the `Date` header of an `.eml` file (its file
date if it has none).

With `--format eml`, **only files ending in `.eml`** (in any case) are read.
Other files, hidden files and directories (a leading `.`, which includes the
`._name.eml` files macOS leaves on other disks) and symbolic links are
skipped. `.eml` files carry no marks, so their messages are imported unread.
Within a directory, files are read in byte order of their names, so `10.eml`
comes before `2.eml`; the order only decides the numbering inside the
archive. An empty `.eml` file is skipped with a warning and makes the import
`partial`.

Compressed files (`.gz`, `.zip`) are refused: unpack them first. With
`--format eml`, a ZIP file inside the directory is skipped, and the import
warns how many there were.

## Duplicates

A message is stored once per message store (an account, or a customer group
whose accounts share one, see [Deduplication](./users.md#deduplication)), by
its exact bytes.
IMAP servers deliver messages with CRLF line endings, while mbox files and
many Maildirs store LF only. So that the copies match, `import` stores a
message whose first line ends in LF with every bare LF turned into CRLF.
Nothing else changes.

Some copies still differ from the IMAP copy, because the program that wrote
them added headers:

- Thunderbird adds `X-Mozilla-Status`, `X-Mozilla-Status2` and
  `X-Mozilla-Keys`.
- Google Takeout adds `X-Gmail-Labels` and `X-GM-THRID`.

These messages are stored a second time. The archive keeps the headers on
purpose: removing them would change the bytes of what you imported.

The piler copy of a mail differs from the IMAP copy as well: piler stores
the message as it arrived over SMTP, while the copy in your mailbox usually
carries one more `Received:` line from your mail server. It is stored a
second time too.

Gmail labels are not turned into folders; a Takeout file becomes one folder.

## From piler

[piler](https://www.mailpiler.org) exports messages only as `.eml` files.
`pilerexport` writes them into the directory it runs in, which the piler
user must be able to write to; `-A` (`--all`) exports the whole archive,
and `--zip FILE` writes a ZIP file instead. Check `pilerexport --help` for
the options of your version.

On the piler server:

```sh
mkdir /var/tmp/piler-export && chown piler /var/tmp/piler-export
cd /var/tmp/piler-export
pilerexport -A
```

Or, as a ZIP file that is easier to copy:

```sh
cd /var/tmp && pilerexport -A --zip piler-export.zip
unzip -d piler-export piler-export.zip
```

Hand the directory to your operator, who copies it into `./import` and
imports it, with a folder name for the files:

```sh
./archivum import piler --from /import/piler-export --format eml --folder piler --dry-run
./archivum import piler --from /import/piler-export --format eml --folder piler
./archivum verify
```

`pilerexport` sometimes reports `verification FAILED` and leaves an empty
file; the import skips such files with a warning (`message skipped: empty
file`) and ends `partial`. Export those messages again, or check them in
piler. `verify` checks the stored files afterwards.

piler and IMAP copies of the same mail are usually stored twice; see
[Duplicates](#duplicates). piler keeps no folders or read marks, so all its
mail lands in one folder, unread.

### piler into a journaled mailbox

When a mailbox is journaled now and piler held its mail before, its piler
export can go into the mailbox's smtp account instead, with
[`--journal`](#into-an-smtp-account). Export the mailbox's mail from piler
(see `pilerexport --help` for how to choose it) and hand it to your
operator, who copies it into `./import` and imports it into the existing
smtp account, here `alice@example.com` owned by the user `alice`:

```sh
./archivum import alice@example.com --journal --user alice --format eml --from /import/piler-alice --label piler --dry-run
./archivum import alice@example.com --journal --user alice --format eml --from /import/piler-alice --label piler
```

The message view shows these messages as "Imported from files: piler". What
the account already received over SMTP is left out: the same `Message-ID`,
`Date`, `From` and `Subject` (see
[Journaling](./journaling.md#bring-in-the-mail-from-before-journaling)), also
when the piler stock was imported into an import account before. This is not
a guarantee against every second copy: a message without a `Message-ID`,
`Date` or `From` is always stored, and so is the same message with other
bytes delivered while the import runs, or imported earlier by a fill; see
[Into an smtp account](#into-an-smtp-account). A duplicate beats a gap.
`.eml` files directly in `--from` need no `--folder` here.

## Into an smtp account

The mail of a [journaled](./journaling.md) mailbox from before journaling
belongs into the same smtp account. A
[fill](./journaling.md#bring-in-the-mail-from-before-journaling) copies it from
IMAP; when it exists only as files (a piler export, an mbox, a Maildir),
`import --journal` brings it in:

```sh
./archivum import journal --journal --from /import/old-mail --format mbox --label "old server" --dry-run
./archivum import journal --journal --from /import/old-mail --format mbox --label "old server"
```

- `journal` must be an existing smtp account (`--user` names its owner when
  several users exist). Nothing is created: an import account, an IMAP
  account, a removed account or a name without an account is refused. A
  disabled smtp account is fine; disabling stops receiving, not storing.
  Without `--journal`, `import` refuses an smtp account and says so.
- Every message goes into the account's folder `JOURNAL`, whatever the
  source folder: subfolders are merged, a message in two of them is stored
  once. `--folder` is refused.
- The rules are a fill's. A message the account received over SMTP is left
  out (*journaled*) when both have the same `Message-ID`, `Date`, `From` and
  `Subject`, compared as described under
  [Journaling](./journaling.md#bring-in-the-mail-from-before-journaling); one
  with the same bytes is *already there*. The values are read from the
  message itself. A message without a `Message-ID`, `Date` or `From` is
  always stored, and so is one that differs in any of the four: a duplicate
  beats a gap. Only the file of a journaled message is removed. There is no
  cut-off; this check covers the overlap with journaling.
- Imported messages have no envelope, so BCC recipients are unknown. The
  message view's **Origin** section says "Imported from files: LABEL".
  `--label` sets the label, 1 to 200 characters without control characters;
  it defaults to the `--from` path. Every run is recorded with its label,
  and a message keeps the label of the run that added it.
- Read marks and dates come from the source as for import accounts.
- `--dry-run` checks the account and lists the folders and counts; the
  journaled check needs every message read, so it only runs for real.

The summary has a `JOURNALED` column and ends with
`ok: read N, added N (N new to the account), N already there, N already journaled, N skipped`.
*New to the account* counts the messages the account did not hold in any of
its folders before, even if the archive held the same bytes from another
account.
Running it again adds nothing new; each run gets a row of its own, and only
what it adds names it.

Only one import, fill, sync or removal of the account runs at a time; a busy
account is refused with "the account is being filled, imported into or
removed". Mail keeps arriving over SMTP meanwhile. A delivery of the same
message with other bytes that arrives during the import can give two
copies, never a gap, as with a fill.

Only messages the account received over SMTP count. Mail a fill imported
from IMAP that is the same message with other bytes is stored a second
time.

**Retention.** Rules on `JOURNAL` and account-wide rules cover the imported
messages. A message retention deleted is not stored again. Once retention
has deleted the journal copy of a message, a file copy with other bytes no
longer matches and is stored; its retention period has
ended too, so the next deletion run lists it again.

## Exchange Online reports from the alternate journaling mailbox

Exchange Online delivers journal reports to an smtp account's journal
address. A report it cannot deliver, because the archive refused it or
deferred it for longer than Exchange Online's 24 hours, goes to the
tenant's *alternate journaling mailbox* instead, as the attachment of a
bounce. Once the tenant exports that mailbox (`.eml` files, an mbox or a
Maildir), `import --exchange-reports` brings the reports back:

```sh
./archivum import journal --exchange-reports --from /import/alternate-mailbox.mbox --format mbox --dry-run
./archivum import journal --exchange-reports --from /import/alternate-mailbox.mbox --format mbox
```

- `journal` must be an existing smtp account that is enabled (`--user`
  names its owner when several users exist). A disabled or removed account,
  any other kind of account and a name without an account are refused, and
  so is the import while the account's group or the instance is at its
  [storage limit](./operations.md#storage-and-quotas); nothing is done then.
  `--journal`, `--folder` and `--label` are not allowed with it.
- A message is a report if it has the header `X-MS-Journal-Report`; in a
  bounce, the report is its attached message (`message/rfc822`) with that
  header.
- **Only reports sent to a journal address of the account are imported.**
  The alternate journaling mailbox collects the failed reports of the whole
  tenant, for every journal address, and may hold other vendors' reports.
  The import takes each report's journal recipients from the bounce's
  delivery status (`Original-Recipient`, `Final-Recipient`), or, without
  one, from the report's own `To:`. A report is imported only if every one
  of them is a journal address of the account, current or old: superseded,
  expired and revoked addresses count, since an account keeps its journal
  addresses until it is purged. An extension after a `+` is ignored, and
  so is the case.
- Every other message is skipped, listed with its position in the source
  and its reason, and nothing of it is stored: `another journal address`
  (the recipients named by their hints, `…abcd`, the last four characters
  of the address before the `@`, or before a `+`; `…` alone if that part
  is shorter than eight characters), `no journal recipient`,
  `not an Exchange Online journal report`, `larger than the limit` or
  `cannot read it` (with `its content cannot be decoded` when a transfer
  encoding of the bounce, the report or the original is damaged). The
  import then ends `partial` (exit code 1). An error of the database or
  the message store ends it `failed` and names the message it arose at;
  run it again once that is fixed. Import the reports listed as
  `another journal address` into the accounts whose journal addresses end
  in those hints;
  [`./archivum account smtp-secret NAME`](../reference/cli.md#smtp-secrets) lists
  an account's journal addresses with their hints (ended ones for 30 days).
- The archive stores the original message from the report, byte for byte,
  as it does for a report delivered over SMTP: in `JOURNAL`, with the
  envelope from the report (sender and recipients, Bcc included; never the
  journal address) and the report's date as the time received. An original
  the account already holds from a delivery or an earlier run gets no
  second location; its envelope gains the report's recipients (counted as
  `MERGED`). So running it again adds nothing.
- The output and the log name journal addresses only by their hints; the
  [audit entry](./audit-log.md) `data.import` has `exchange_reports: true`
  and no address.
- `--dry-run` checks the account and lists the folders and counts; the
  report checks run only for real.

Only one import, fill, sync or removal of the account runs at a time, as
for `--journal`. Deliveries go on meanwhile.

## Running an import again

Running the same import again adds only what is not in the folder yet, so an
interrupted import (Ctrl-C, a crash) can simply be run again. Every batch of
100 messages is saved at once; the rerun reads the source from the start,
skips what is stored and continues the numbering. Messages already archived
from IMAP get a second location in the import account, not a second file.

Only one import into an account runs at a time. While it runs, the account
cannot be removed, and the web UI shows it as *Importing…*.

## Limits

- Messages larger than `--max-message-size` (default `256MiB`) are skipped
  with a warning; the import then ends as `partial` with exit code 1.
- At most 10,000 folders per import. Folder names must be valid UTF-8
  without control characters, at most 1,000 bytes.
- Supported mbox variants: mboxrd and mboxo (`>From ` lines are unescaped).
  A line counts as the start of a message if it starts with `From `, follows
  an empty line (or starts the file) and contains a time and a four-digit
  year; this keeps most unescaped `From ` lines in bodies inside their
  message. `Content-Length` based mboxcl2 files are not supported.
