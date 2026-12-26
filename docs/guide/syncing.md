# Syncing

A sync copies new messages from an account into the archive. It never
changes anything on the server.

## How a sync works

For each selected folder:

1. The folder is opened read-only with `EXAMINE`.
2. If the folder's `UIDVALIDITY` changed since the last run, the server has
   renumbered it. The folder is scanned again from the start; deduplication
   prevents duplicate files.
3. Messages with a UID above the last archived one are fetched with
   `BODY.PEEK[]`, which does not set the `\Seen` flag.
4. Each message is stored as `data/messages/ab/cd/<sha256>.eml`, or
   encrypted as `<sha256>.enc` with [encryption at rest](../reference/security.md#the-archive-key)
   on; the hash is always that of the original bytes. If a file
   with the same content exists, only a new *location* (account, folder, UID)
   is recorded.
5. Headers and body text are indexed for search. Batches of 100 messages are
   committed together with the folder's last UID, so an interrupted sync
   continues where it stopped.

Messages deleted on the server stay in the archive; a
[reconcile](#reconcile) finds out which ones those are.

## Starting a sync

| How | What it syncs |
|---|---|
| Schedule of the web server | Every enabled account whose last sync started more than its interval ago, except accounts not on the schedule. |
| **Sync** button on the account page | That account, also when it is disabled. |
| **Check server** button on the account page | That account, and then [reconciles](#reconcile) every folder not compared in the last 5 minutes. |
| **Sync all** button | All enabled accounts, also those not on the schedule. |
| `./archivum sync` | All enabled accounts, also those not on the schedule. It ignores the intervals: cron decides when it runs. |
| `./archivum sync --account NAME` | Only that account, also when it is disabled. |
| `./archivum sync --reconcile` | Syncs and reconciles every selected folder now (combines with `--account`). |

The `./archivum sync` rows are the operator's; in a hosted instance the web
server runs all the time, so its schedule and the buttons are what you use.
[Import accounts](./importing.md) are never synced, not even by name: the
operator runs `import` again to add mail to them.

The web server works through its queue one account at a time, so a large
first sync does not open many connections at once.

## The schedule

The web server checks every minute which accounts are due. An enabled
account is due when its last sync, of any kind, started at least its
interval ago; one that never synced is due at once.

The default interval is set by the operator, `ARCHIVUM_SYNC_INTERVAL`
in the instance's `.env`:

```sh
ARCHIVUM_SYNC_INTERVAL=6h    # default
ARCHIVUM_SYNC_INTERVAL=30m   # at least 5m
ARCHIVUM_SYNC_INTERVAL=0     # off for every account: sync only by hand
```

The operator applies a change with `docker compose up -d web`. To sync one
account more or less often, give it its own interval (below); that needs no
operator.

### Per account

Each IMAP account can have its own interval, under **Schedule** → **Edit**
on the account's page (or, by the operator, with
[`./archivum account set-schedule`](../reference/cli.md#accounts)):

- **Default**: `ARCHIVUM_SYNC_INTERVAL`.
- **Every 15 minutes** to **every day**, or on the command line any whole
  number of minutes from `5m` to `720h`.
- **Not on the schedule** (`manual`): the schedule skips the account.

`ARCHIVUM_SYNC_INTERVAL_MIN` (default `5m`, set by the operator) is the
shortest interval the server syncs any account at. Accounts with a shorter
interval sync at the floor; their own value stays stored and applies again if
the floor is lowered. The web UI hides the shorter choices. With
`ARCHIVUM_SYNC_INTERVAL=0` no account is synced on a schedule, whatever its
own interval.

**Not on the schedule** is not the same as **Disable**:

| | Disabled | Not on the schedule |
|---|---|---|
| Web server schedule | skipped | skipped |
| **Sync** button, `./archivum sync --account NAME` | syncs | syncs |
| **Sync all**, plain `./archivum sync` (cron) | skipped | syncs |
| Failure streak and alerts | never (always `ok`) | yes, after failed syncs |
| Stale | never | never |

A short interval reaches `ARCHIVUM_ALERT_AFTER_FAILURES` failed syncs
sooner, and an account with a wrong password tries to log in at every
interval. The account's page shows its interval and next sync; the operator
sees the same in `./archivum status`.

## Do you need cron?

No: the `web` container runs all the time, and its schedule syncs every
enabled account. The rest of this section is for the operator. Without the
web server, schedule the one-shot command instead, for example every hour:

```text
0 * * * * cd /path/to/your/installation && docker compose run --rm -T archivum sync >> sync.log 2>&1
```

This starts in about a second. `./archivum sync` works too, but first checks
whether the image needs rebuilding, which costs a few seconds per run. The
plain `docker compose run` does not rebuild, so after an update run
`./archivum migrate` once (see [Upgrades](./operations.md#upgrades)); it rebuilds the
image that cron and the web server use.

cron runs with a minimal `PATH`. If `docker` is not found, add a line such as
`PATH=/usr/local/bin:/usr/bin:/bin` at the top of the crontab. `sync` exits
non-zero if any account failed, and with 75 when a
[storage limit](#paused-at-a-storage-limit) paused it. Without the web
server, `sync` also writes the storage states and sends their alerts at its
end, with the other alerts (see
[Which process writes the states](./operations.md#how-exact-the-limits-are)).

## Reconcile

A sync only fetches messages with UIDs above the last archived one. It does
not notice when a message is deleted on the server later, or when its flags
change. A reconcile compares a folder with the server and records both:

- Messages the server no longer lists are marked **no longer on the
  server**. They stay in the archive, in search, in conversations and in
  exports.
- A message listed again under the same UID loses the mark.
- Flags (`\Seen`, `\Answered`, `\Flagged`, …) are updated to the server's.
  `\Recent` is never stored: it only describes one session.

It runs right after a folder's sync, on the same connection and under the
same [lock](#one-sync-per-account), so it never overlaps a sync, another
reconcile or the deletion of the account.

### What it costs

After `EXAMINE`, a reconcile sends one command,
`UID FETCH 1:* (UID FLAGS)`. The server answers with every UID and its flags,
no bodies. Nothing is written to the server: no `STORE`, no `EXPUNGE`, no
read-write `SELECT`.

Measured against a local test server:

| Messages in the folder | Time | Extra memory |
|---|---|---|
| 100,000 | 0.6 s | 22 MB |
| 500,000 | 4 s | 30 MB |
| 2,000,000 | 14 s | 153 MB |

On a real server the transfer adds roughly 40 bytes per message. Only rows
that change are written to the database.

Folders with more than 2,000,000 messages are not reconciled; the sync of
such a folder ends `partial` with an error that says so and names
`ARCHIVUM_RECONCILE_MAX_MESSAGES`, the setting that raises the limit (see
[IMAP limits](./operations.md#imap-limits)).

### When it runs

A folder is reconciled when its last reconcile is older than
`ARCHIVUM_RECONCILE_INTERVAL` (default `24h`, set by the operator), by the
web server's schedule and by `./archivum sync` alike. So a daily cron job reconciles
daily, and a folder whose reconcile failed is retried with the next sync.

```sh
ARCHIVUM_RECONCILE_INTERVAL=24h   # default
ARCHIVUM_RECONCILE_INTERVAL=1h    # the minimum
ARCHIVUM_RECONCILE_INTERVAL=0     # only with the button or --reconcile
```

A folder is reconciled only after it synced without error in the same run.
If the listing breaks off or holds fewer messages than the folder, nothing
is marked and the sync ends `partial`. A failed reconcile does not count
toward [alerts](#alerts): the folder's mail is archived.

### Renumbered and vanished folders

When the server renumbers a folder (`UIDVALIDITY` changes), the sync scans
it again and stores a new location for every message still there. The
reconcile then marks the old locations as gone. The message view shows them
as *renumbered*, and the messages do not count as gone, because their new
location is present.

A folder that the selection includes but the server no longer lists has all
its messages marked gone, and a warning is logged. Folders excluded from the
selection are never checked: whether their mail is still on the server is
unknown, not gone.

Removed accounts are never reconciled, and [import accounts](./importing.md)
have no server.

### What "only in archive" means

A message counts as **only in the archive** when it has locations in your
IMAP accounts and all of them are gone. A message moved to another folder on
the server is not: its new folder has it. A message also found in an import
account still counts, because the import says nothing about a server.

The navigation entry **Only in archive** lists these messages, and the
account page shows their number per account (`GONE` in `./archivum status`). The
folder counts in the folder column keep counting gone messages: the archive
still has them.

Each user only sees their own accounts' state. If two users archived the
same message and only one deleted it, only that user sees it as gone.

### Log

After a reconcile that changed anything, the log has one line per account
with the number of reconciled folders and of messages gone, back and with
new flags. A warning is logged when one folder loses at least 100 messages,
or at least 10 % of them, in one run, and when a folder vanished. The log
names folders and counts, never subjects or addresses.

### Alert for mail deleted on the server

With a [webhook](./operations.md#webhook-alerts) set up by the operator, a run
that finds many of an account's messages deleted sends one alert. It counts
**messages that lost their last copy on the server** in that account during the
run:

- A message moved to another folder of the account is not lost, nor is a
  renamed or renumbered folder: the messages are still on the server.
- A folder's first reconcile never counts. It finds what was deleted before,
  for example everything deleted before the upgrade that brought reconcile.
- Copies in other accounts, also of other users, do not matter.

The run alerts when it lost **at least 100 messages**, or **at least 10**
that make up **at least 10 %** of the messages the account had on the server
before. Losing 3 of 40 drafts does not alert; losing 12 of 20 messages does.

Each run alerts at most once per account. Losses spread over several runs,
each below the threshold, do not add up. A run stopped by a shutdown after
some folders were reconciled still alerts for those.

A message moved into a folder whose sync failed in the same run counts as
lost, because its new copy is not archived yet. The next run of that folder
finds it; the alert says that the messages stay in the archive.

An alert that cannot be delivered is retried like the
[sync alerts](./operations.md#webhook-alerts) and dropped 24 hours after the
run, so setting up a webhook later never sends old losses.

### CONDSTORE

Servers with CONDSTORE or QRESYNC could report only the changes since the
last run. archivum does not use them yet; a full UID listing works with
every server.

## One sync per account

A PostgreSQL advisory lock guards each account. When the schedule, a button
and `./archivum sync` try to sync the same account at once, only the first runs;
the others skip it (`./archivum sync` prints `skipped`). The lock belongs to a
database connection, so a crashed process cannot leave it behind. A sync
interrupted by a crash is shown as failed with the error `interrupted` the
next time the account is synced.

## Paused at a storage limit

When the operator set a [storage quota](./operations.md#storage-and-quotas)
and the account's customer group or the whole instance reaches it, or the
disk runs low, new mail is not archived until space is freed:

- The schedule skips the account; the **Sync** button and `./archivum sync`
  answer that the storage limit is reached (`409` with the code
  `storage_full` in the API, exit code 75 on the command line).
- A sync that is running when the limit is reached saves what it fetched
  and stops before the next message. Its run is `partial` with the error
  `storage_full: the storage limit is reached; new mail is archived again
  once space is freed`. It does not count as a failed sync, sends no alert,
  and the account is not stale while paused.
- Once the operator raises the quota or frees space, the next sync goes on
  where the paused one stopped. Mail deleted on the server in the meantime
  is not archived.

Users of the account learn only that storage is full, not which limit was
reached or how much other accounts use.

## Sync status

The Accounts page shows for each account whether it is syncing and when its
last sync ended and how; the account's page shows it under *Last sync*, with
the messages fetched and new so far while it syncs. The page refreshes every
2 seconds while a sync is waiting or running, and every 30 seconds otherwise,
so syncs from the schedule or the command line show up too. `./archivum status`
prints the same per account.

*New* counts the messages the account did not hold before, in any of its
folders, even if the archive already held the same bytes from another
account. A message moved to another folder on the server, or fetched again
after a `UIDVALIDITY` change, is not new; one that retention deleted and
that comes back is. Syncs before version 1.5.3 keep the figure they
recorded then.

A sync ends as `ok`, `partial` (some folders failed, or could not be
reconciled; the others are archived; or it [paused](#paused-at-a-storage-limit)
at a storage limit) or `failed` (for example a wrong password).

An account that [signs in with Microsoft or Google](./accounts.md#sign-in-with-microsoft-or-google)
gets a fresh access token from its provider before it connects. When the
provider no longer accepts the account's grant, the sync fails at once,
without connecting to the mail server, with "sign-in with Microsoft expired
or was revoked; reconnect the account", and the account shows **Sign-in
needed** until its owner [reconnects](./accounts.md#reconnect) it. Scheduled
syncs keep trying, and keep failing, until then.

The account's page also shows how many messages are no longer on the server
(*Only in archive*, a link to them) and when the account was last compared
with the server, with what the last run found.

## Alerts

An account counts as **failing** when its last
`ARCHIVUM_ALERT_AFTER_FAILURES` syncs (default 3) failed in a row, from
the schedule, a button or `./archivum sync` alike. It counts as **stale** when no
sync succeeded within two of its sync intervals, at least one interval plus
an hour (counted from when it was added, if it never did). Accounts the
schedule does not sync are never stale. Both states show in the web UI and
in [`/healthz/sync`](./operations.md#healthz-sync), which the operator
monitors; a failing account also sends an alert if the operator set up a
[webhook](./operations.md#webhook-alerts). `ARCHIVUM_ALERT_AFTER_FAILURES`
is the operator's setting.

A sync that is running or waiting makes no account stale for a while: a
running one counts from its start, and one the web server has taken from the
queue counts from then, also while it waits for a `./archivum verify` or a
deletion to finish with the archive's files (the account shows "Waiting to
sync…"). So a sync that hangs, or waits for ever behind a verify that hangs,
is still reported; a normal verify ends well before that. An account that
only waits in the queue counts from now, because the sync ahead of it is
reported. A sync that `./archivum sync` started waits for a verify the same way,
but the web server does not see it while it waits.

What counts:

- A `failed` sync extends the streak, also one whose sign-in the provider
  refused: such an account is failing after the same number of syncs, while
  the web UI shows *Sign-in needed* from the first.
- An `ok` sync ends it.
- A `partial` sync in which a folder failed extends it too, as long as one of
  the failed folders has not synced since the streak began, or did not sync in
  the sync before either. So a folder that keeps failing makes the account
  failing, while single failures of different folders do not add up. (With
  `ARCHIVUM_ALERT_AFTER_FAILURES=2`, two different folders that fail one after
  the other are enough.) Once every folder has synced again, the streak ends.
  A folder that stores new mail before it fails counts as synced. One that a
  sync did not reach, because the connection was lost and could not be made
  again, counts as failed.
- A `partial` sync in which every folder synced and only the
  [reconcile](#reconcile) failed ends it.
- A folder that stops before a
  [message over 256 MiB](./operations.md#a-message-over-256-mib) always
  extends it.
- A folder that is deleted on the server or excluded no longer counts.
- A sync stopped by a shutdown, a sync shown as `interrupted` after a crash,
  and a sync skipped because another one runs change nothing.
- Imports are never counted.

Each failing streak sends **one alert** when it reaches the threshold and
**one recovery** when it ends, however many syncs fail in between. If the
account recovers before the alert went out, nothing is sent.
Stale accounts do not send alerts; `/healthz/sync` reports them.

Alerts and recoveries end silently when the account is disabled, removed or
deleted. A disabled account keeps its state: enabled again while still
failing, it sends no second alert, and its next successful sync sends the
recovery. If it was disabled before its alert went out, the alert follows
once it is enabled again.
