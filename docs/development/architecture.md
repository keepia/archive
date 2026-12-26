# Architecture

One Go binary does everything: the command line, the sync and the web
server with the embedded UI. PostgreSQL holds metadata, the search index and
account settings; message files live on disk.

```
IMAP servers ──(EXAMINE, BODY.PEEK[])──▶ internal/imapsync
                                              │
                                              ▼
                                       internal/archive ──▶ internal/blobstore ──▶ data/messages/ab/cd/<sha256>.eml
                                       (sync, schedule)  ──▶ internal/store ──────▶ PostgreSQL
                                              ▲                      ▲
                                              │                      │
cmd/archivum (CLI) ───────────────────────────┘                      │
internal/web (JSON API, UI from web/) ───────────────────────────────┘
```

## Packages

| Path | Purpose |
|---|---|
| `cmd/archivum` | Command line (cobra). |
| `internal/archive` | Sync of accounts and folders, deduplication, header parsing, the background `Runner` with its schedule, `reindex`, `verify` and `export`. |
| `internal/mailbox` | mbox and Maildir writers for `export`; readers and source walkers (Thunderbird, Apple Mail, Maildir++) for `import`. |
| `internal/imapsync` | Read-only IMAP client on top of go-imap v2. |
| `internal/blobstore` | Content-addressed `.eml` storage, or `.enc` with encryption at rest: files are named by their SHA-256 and published and removed durably (see [Blob durability](#blob-durability)). |
| `internal/contentcrypt` | The sealed values of content encryption per account in PostgreSQL and the wrapping of the content keys (see [Content encryption](#content-encryption)). No database. |
| `internal/mime` | MIME parsing: text for the search index, parts and HTML for display. `IndexText` prepares every text that is indexed, bodies and attachments, for PostgreSQL's text parser: it splits very long stretches without blanks (see [Security](../reference/security.md)). |
| `internal/attachtext` | Text of attachments for search: plain text, CSV, TSV, Markdown, HTML, Office files (DOCX, XLSX, PPTX, ODT, ODS, ODP) through `archive/zip` and `encoding/xml` in the Go heap (allow-listed parts only, fixed limits counted after decoding, beside the PDF slot), and PDFs through PDFium compiled to WebAssembly in wazero (no file system, network or environment; one PDF at a time per process; a new instance per document). OCR of scanned PDFs: pages rendered by PDFium and recognised by Tesseract (German and English, `github.com/pklnx/tesseract-wasm`) compiled to WebAssembly in wazero, under the same rules, with a memory limit of 192 MiB per document. No database. |
| `internal/store` | PostgreSQL access: migrations (goose), queries (sqlc), the per-account sync lock, the blob lock, the attestation fence and the migration lock. `migrate` and `migrate down` hold the command lock (advisory lock class `0x6d68`, key 0) for the whole command on a connection of its own outside the pool; goose's session lock is taken by a locker of our own (`gooselock.go`) on the connection that runs the migrations, from a short-lived pool of its own (one extra connection per call) whose teardown frees a lock left on a given-up connection (#269). Both commands open the store with `ForMigrations` (`client_connection_check_interval` and TCP keepalives), so the server frees a killed command's locks. What an operator sees of this (two runs wait for each other, the holder message, the time limits, what `migrate status`, `backup` and `serve` do) is in the CLI reference under [`migrate`](../reference/cli.md#migrate). `serve` and `worker` take the command lock at start too (see [Start-up of serve and worker](#start-up-of-serve-and-worker)). |
| `internal/attest` | Formats of the tamper-evidence chain: the signed text of an attestation, leaves files, the attestation file and the key files (key sets: Ed25519, optionally with an ML-DSA-65 partner), and the signed statement of a GoBD export (`statement.go`). No database. |
| `internal/gobd` | The GoBD export, [format v1](#gobd-export-format-v1): the writer with its directory and ZIP sinks, README.txt, index.xml, SHA256SUMS, and the offline `export verify`. No database. |
| `internal/csvsafe` | The leading `'` that keeps spreadsheets from reading a CSV cell as a formula; used by the audit CSV, the deletion preview and the GoBD export. |
| `internal/timerange` | Times for output, kept within the years 1 to 9999 (API answers through `encodeJSON` in `internal/web`, exports, command line), and exact positions in lists ordered by time (list cursors, backfill payloads). Stored times stay exact. Standard library only. |
| `internal/notify` | Alerts for accounts whose syncs keep failing, and for recurring fills whose runs do: compares each failure streak with what was last announced and posts the difference to a webhook. Leases in `account_sync_health` keep two notifiers from sending the same alert. It also sends the `loss_alerts` that sync runs wrote and the storage transitions of `storage_states`. With alert mail on, a mail pass after each webhook pass queues the `notify_mail` jobs of the transitions due by the mail's own state, so a failing webhook neither holds mail back nor adds any (see [Alert mail](#alert-mail)). |
| `internal/alertmail` | Alert mail to admins (#397, part 5): the SMTP client for the configured relay (TLS required, timeouts), the composed message and its texts in German and English, and the `notify_mail` job. `mailtest` is an in-process relay for tests. |
| `internal/jobs` | Background jobs on the queue in the `jobs` table: the registry of kinds and the bounded pool that `serve` and `worker` run (see [Background jobs](#background-jobs)). |
| `internal/web` | HTTP server, JSON API, request protection, embedded UI (`internal/web/ui`). Every route is listed once in `routes.go`, with the access it needs (session only, login, public, session and API key with `read` or `sync`, or only an API key or device with `annotate`); `authenticate` enforces it, `openapi.yaml` describes it, and a test fails when the two differ. A request with `Authorization: Bearer ma_…` is authenticated by its key alone and skips the Origin check (`api_keys.go`). |
| `internal/crypto` | AES-256-GCM for stored passwords. |
| `internal/blobcrypt` | Encryption at rest: the STREAM-AES-256-GCM file format, the keyring and the archive key (see [Encryption at rest](#encryption-at-rest)). Standard library only; no database. |
| `internal/config` | Configuration from environment variables. |
| `internal/imaptest` | In-memory IMAP server for tests. |
| `internal/testwait` | Waiting in tests: `Signal`, a broadcast, and `Until`, which checks a condition again after each signal instead of on a timer. |
| `web/` | Web UI source (React, TypeScript, Vite, Carbon Design System). |
| `docs/` | This documentation (VitePress). |
| `tools/demo` | Demo server with made-up mail, used for screenshots. |
| `tools/imap-testserver` | IMAP server for the Compose smoke test. |

## Data model

| Table | One row per |
|---|---|
| `users` | Login for the web UI: name, Argon2id hash, admin flag, `locked_at`. |
| `sessions` | Login session: SHA-256 of the cookie token, user, last use, expiry. |
| `accounts` | Account: `kind` (`imap`, or `import` for mail from files), owner (`owner_id`), server, login, encrypted password, folder filters, `enabled`, `removed_at`. Names are unique per owner. Import accounts have port 0 and are never enabled; check constraints enforce both. |
| `folders` | Folder of an account, with its `UIDVALIDITY`, last archived UID, last sync time and `last_reconciled_at`. |
| `message_stores` | Message store (see [Message stores](#message-stores)): store 0, the legacy store, without owner; later stores belong to one customer group (`group_id`) or one account (`account_id`). Append-only. |
| `messages` | Message content in one message store (by `store_id` and SHA-256, see [Message stores](#message-stores)): size, subject, sender, recipients, date, path of the file, body text and search vector, attachment names, the links to other messages (`in_reply_to`, `reference_ids`, `thread_id`) and `index_version`. |
| `message_locations` | Place where a message was seen: folder, `UIDVALIDITY`, UID, flags, internal date, `last_seen_at`, and `gone_at` once a reconcile found it missing on the server. `fill_id` names the fill that imported a location into an smtp account (`NULL` otherwise). `attachment_text_ok`: whether the location shows its message's attachment text in search (see [Attachment text per location](#attachment-text-per-location)). |
| `smtp_fills` | Fill of an smtp account from an IMAP mailbox: server, login, the password (encrypted, only while it runs or keeps running), folder filters, the cut-off of a one-time fill, status. A recurring fill has `recurring_since`, `keep_running`, its own `interval_seconds` (`NULL` for the server's), `run_started_at` and the trash and spam folders its last run skipped (`unconfirmed_folders`). `folder_prefix` is set only for fills from before fills wrote into `JOURNAL`. One running fill per account (partial unique index). |
| `smtp_fill_folders` | A fill's progress in one IMAP folder: the server's `UIDVALIDITY` and last UID, the archive folder it writes into, `done`, the counts (of the last run for a recurring fill, `waiting` included) and the error. |
| `smtp_fill_health` | The failure streak of a recurring fill and what the notifier last announced about it, like `account_sync_health` for IMAP accounts. |
| `envelopes` | SMTP envelope of a location of an smtp account (`location_id`): MAIL FROM, the recipients (`rcpt_to`, Bcc included), the time received, client IP and HELO, sealed with content encryption. `addr_keys` (00058): its address keys (see [Envelope address keys](#envelope-address-keys)). |
| `sync_runs` | Sync or import of an account: start, end, status, counters (also of the reconcile), error. |
| `loss_alerts` | Alert about messages an account lost on the server in one sync run, with its delivery state. |
| `audit_log` | Event of the [audit log](../guide/audit-log.md): time, actor, user ID and name, action, target, client IP, user agent, details (JSONB). Partitioned by month; append-only by trigger. No foreign keys to users or accounts, so entries outlive them. |
| `audit_user_agents` | Distinct user agent string, referenced from `audit_log`. |
| `attachment_texts` | Extracted text of one attachment of a message (`message_sha256`, `part_index` as in the parts API): file name, status (`ok`, `truncated`, `no_text`, `encrypted`, `too_large`, `failed`, `timeout`), the text for `ok` and `truncated`, and a generated `tsvector` with a GIN index. `ocr_version` (00057): 0 while OCR has not tried a `no_text` PDF, else the OCR version that tried it; on `ok` or `truncated` rows above 0 it marks text from OCR. Non-PDF rows are inserted tried. The partial index `attachment_texts_ocr_pending_idx` holds the rows OCR still has to try. Deleted with its message. |
| `attachment_index_state` | Extraction state of a message with attachments: `version`; the message is done at `store.AttachmentIndexVersion`, also without text (no readable attachment, an unreadable file). Deleted with its message. Version 2 (#127) adds the rows of Office parts to a version-1 copy (insert without delete, capped at what the copy's rows left of 20 attachments and 1 MiB; `OfficeOnly` extraction when no location is needed); a full extraction that meets a version-1 state written meanwhile adds the same way; OCR accepts a change from 1 to 2 (`rowsKept`). |
| `offline_changes` | Change of a location, a body text, attachment texts or a user's own tags and note, for the offline copies on devices; written by triggers, kept 70 days (see [Offline copies: the change log](#offline-copies-the-change-log)). |
| `message_annotations` | Entry of a user on a message: their own tags and note, only for them (see [Tags and notes](#tags-and-notes)). |
| `offline_feed` | The one row of that log: its epoch, the pruning horizon and the identity of the database. |
| `jobs` | Background job (see [Background jobs](#background-jobs)). |
| `storage_*` | Storage usage (see [Storage usage](#storage-usage)): the instance counters (`storage_counter_base`, `storage_counter_deltas`), the group deltas between snapshots (`storage_group_deltas`), the last snapshot per group and account (`storage_usage_groups`, `storage_usage_accounts`) and of the instance (`storage_snapshot`), the refresh requests (`storage_refresh_requests`), and the quota states with their alert outbox (`storage_states`). `customer_groups.quota_bytes` is a group's quota. |

Deduplication is by exact content, within a message store (below): the
same bytes in two folders of one store give one `messages` row and two
`message_locations`. The same mail delivered twice with different headers
(for example different `Received` lines) is stored twice.

Each account writes into one store: its group's store if the group
deduplicates (or waits for its choice), otherwise a store of its own. So a
message in two users' accounts is stored once only inside a deduplicating
group; rows from before the stores (store 0) are reused by every store that
held them at the upgrade. A user sees a message if at least one of its
locations is in one of their accounts (removed accounts included), and only
those locations. Every query of the web API takes the user's ID for this;
the CLI, the schedule and `sync` work on all accounts. An account without
owner exists only before the first user is created, who then gets it.

### Message stores

A message row, its file and the rows that depend on it belong to a
**message store** (#35). The key of `messages` is `(sha256, store_id)`; the
hash comes first, so a lookup by hash and the walkers' cursor use the key as
they used the hash before. `message_locations`, `attachment_texts`,
`attachment_index_state`, `jobs` (message jobs), `deletion_candidates` and
`blob_removals` carry the `store_id` of their copy, and their foreign keys
name `(store_id, sha256)` (`ON UPDATE CASCADE`, for a row that moves to
another store). `deleted_messages` and `deletion_marks` have a nullable
`store_id`: `NULL` for records written before stores.

Store 0 is the legacy store: migration `00047_message_stores` put every
existing row there. Migration `00048_store_per_account` retires it for new
writes: `accounts.store_id` names each account's store, chosen once by the
trigger function `account_store_for` (a group store for a group whose
`customer_groups.deduplicate` is true or NULL, waiting; otherwise a new store
of the account, also without an owner). That function is the one place
encrypted accounts (#22) hook into: an account inserted with its content
encryption not off always gets its own store (`00053_content_encryption`,
see [Content encryption](#content-encryption)). A group's setting is fixed
(`deduplicate_fixed_at`) by the first account that enters it, through
`customer_group_entry`, which takes `FOR NO KEY UPDATE` by the fixing
`UPDATE` or `FOR SHARE`, so entries, setting changes and the later choice are
serialized; the trigger `customer_groups_deduplicate_guard` refuses a change
after that (SQLSTATE `KA003`) and any write of NULL. `message_stores` has at
most one store per group and per account (unique `group_id`, `account_id`).
The store choice and an owner change read the owner's group `FOR SHARE`,
which conflicts with every update of the user row, a direct SQL `UPDATE`
of `users.group_id` included: a move waits for an account insert in
flight, and its deferred check (`users_store_move`) then sees the account.

A store reuses another store's row (store 0, or a group store an account
left in part 3) only while it **holds** it: `store_holdings (store_id,
sha256, row_store_id, locations)` counts the store's locations on that row.
The AFTER trigger `message_locations_store_guard` keeps it (on insert,
delete and changes of `store_id` or `folder_id`; an upsert that ends as an
update changes nothing), locks the reused row `FOR SHARE`, and refuses
(SQLSTATE `KA001`) a location on another store's row without a holding and
an own-store location while the store holds the hash elsewhere. A save
decides per message with two primary key probes of its own store
(`messages`, `store_holdings`; `Lookup`), never by what other stores
hold, and refuses the batch with `ErrStoreChanged` when the store, a
holding or a known row changed by its transaction (sync and fill redo it
up to 3 times, `maxRedos` in `internal/archive`; SMTP answers `451`). An account leaves its
group only with its own store and no holding (`account_move_blocker`,
`'separate'` and `'split'`; the deferred triggers refuse with `KA002`).
`StoreSharing` lists every row or file that two groups' stores share.

The **storage split** and the **separation** (part 3, `internal/archive/split.go`,
`internal/store/split.go`, migration `00049_store_split`) end that reuse.
Both settle one row per transaction with `SettleRow`, under the shared
blob lock and the attestation fence (`inWriteTx`): the row `FOR UPDATE`
(saves that reuse it wait), its locations `FOR UPDATE`, then a copy for
each further holder (`InsertSplitCopy`, `split_from_seq` = the original's
seq, so the attestation leaf and `archive_seq =
coalesce(split_from_seq, seq)` stay; attachment text and state; the
holder's locations move, which drops its holding) or, for a separation
whose account alone uses a row of an active store, a move (`store_id` and
`stored_path` change, the foreign keys cascade, message jobs are re-keyed,
the old file goes to `blob_removals` for the grace period). Files are
written before the transaction, which checks they exist. Rows with a
pending candidate of an open deletion run or a queued or running message
job are deferred, except for a queued `attachment_ocr` job (#163: it may
wait for days, or for good with OCR off): the transaction locks such jobs
(`LockQueuedOCRJobs`, so a claim, `SKIP LOCKED`, passes over them until
it ends) and a move re-keys them; a copy whose texts still wait for OCR
gets its own job (`queueMovedOCR`, `PriorityBackfill`). The split (`store_split`, key `v1`) walks the rows of
retired stores; progress is in `store_split_state` and
`store_split_groups`. A store switch (`store_switch`, plpgsql: the account
`FOR UPDATE`, a new store, the retired rows `FOR NO KEY UPDATE`, the
account's locations `FOR UPDATE`, the new store's holdings, the group
store's holdings reduced) moves an account to its own store; it is
recorded in `store_separations` and followed by a `store_separate` job
(`a<account>`). A waiting group's choice "off" queues `store_separate`
`g<group>`, which switches each account, retires the group store and
queues the split. No row is deleted by either job.

A hash can so have several **copies**, one per store:

- **Files.** Store 0 keeps `messages/ab/cd/<sha256>.eml` (or `.enc`); a
  store `n` writes `messages/s<n>/ab/cd/<sha256>.eml`
  (`blobstore.RelPathIn`, `EncPathIn`). `Walk`, `MessagesAfter` (store 0,
  then the stores by number), `OrphansAfter`, `HasMessages`, `ExistsIn` and
  `RemoveIn` know both layouts; `verify` checks a row against its own
  store's path (`bad-path` otherwise) and calls a file an orphan when its
  store has no row of the hash.
- **Reads.** What a user sees is decided per location, as before: a copy
  counts if one of its locations is in the user's scope. The lists, search,
  threads and conversations show one row per hash: of the copies with a
  location in the scope, the one in the lowest store (a `NOT EXISTS` on a
  scope location in a lower store; store 0 needs no lookup). The detail
  names that copy (`MessageDetail.Store`), and raw, HTML and parts open its
  file; the locations shown are those of every copy in the scope. Counts are
  distinct hashes. The mbox and GoBD exports read each location's message
  from its own copy and list a hash once; GoBD takes `archive_seq` from the
  copy with the lowest `seq` in the selection.
- **Writes and jobs.** A message job's key names the copy:
  `message_job_key(store_id, sha256)` in SQL, `store.MessageJobKey` in Go,
  the hash alone for store 0 (so jobs queued before the migration keep their
  keys) and `s<store>/<sha256>` otherwise. Each copy has its own extraction
  state and attachment text, so two copies get two extraction jobs.
- **Retention.** Candidates, deletions, tombstones and file removals are per
  copy: a copy goes when none of its own locations is retained or held, and
  another store's copy is not touched. The tombstone guard matches the
  tombstone by `message_seq`, the retention guard reads the location's own
  copy, and the storage guard lets a row change its store only from a
  group's store to a store of an account in that group. The preview counts
  and sizes per hash.
- **Walkers.** Every batch walker pages by `(sha256, store_id)` (or with the
  store as the last key column), so a page boundary between two copies of a
  hash loses neither: verify's row walk, reindex, deletion candidates, due
  file removals, the attachment backfill and repair, and the conversion of
  old fills.
- **Attestations.** A leaf stays `(seq, sha256)`. Each copy is a row with
  its own `seq`; the rows of 1.8.0 keep theirs, so every chain verifies
  unchanged.

Store 0 can be rolled back: the migration's Down restores the keys by hash,
and refuses while a row is outside store 0.

### Lookups by message hash

The message view, `/html`, `/raw`, `/parts/{n}` and `POST /api/offline/raw`
take a SHA-256 from the caller. Their lookups (`GetMessageSummary`,
`ListLocations`, `OfflineFiles`) and the one of tags and notes
(`VisibleHashes`; `OfflineHashLocations` in the offline feed) start from the
folders of the scope and look for the hash in those, through
`message_locations_folder_sha_idx`,
never from the hash through `message_locations_sha_idx`
(pklnx/archivum#262). So the work depends only on the scope's folders:
a message that only others hold costs the same as one that does not exist,
and copies in other accounts add nothing to one the reader has. The scope
predicate still decides what is found; the folder list only leaves out
folders that are not granted.

- **One hash**: one index probe per folder. The hash is compared as a range
  and with a value from `unnest`, not with the parameter, because the
  planner otherwise may take the index over the hash alone.
- **Several hashes** (`OfflineFiles`, `VisibleHashes`,
  `OfflineHashLocations`): one index scan over all folders and hashes. Its
  `ORDER BY` keeps the planner on that index.
- **Settings.** The queries run only in a transaction that first runs
  `LocalHashLookup`: no JIT compilation, sorts or sequential scans
  (`hashLookup` in `search.go`; the queries for several hashes in their
  snapshot). Nothing
  inside `hashLookup` uses the pool.
- **Cost.** One probe per folder in scope, so a reader with thousands of
  folders, such as an auditor over many accounts, pays for each of them.

`TestHashLookupReadsScopeOnly` counts the rows read, `TestHashLookupPlan`
checks the plans, and a new query for a scope that compares a hash fails
`TestHashQueriesListed` until it is listed there with its reason.

The message a conversation is asked for is found the same way. A list with
`thread=` and a key in the form of a hash runs only if the scope sees a
message with this hash, or if a message has this text as its thread ID
(`HashIsThreadID`). So a hash nobody has and one only others have cost the
same, unless a message has this text as its thread ID; then the list runs as
for any other thread key. The other members of a conversation are found by
their links (see [Conversations](#conversations)). The marks for messages
seen only through a share (`ListShareOnlyLocations`) look up the messages
just shown by hash and read all their copies; starting from the reader's
folders would cost many times more (pklnx/archivum#264).

### UIDVALIDITY and counts

When a server renumbers a folder (a new `UIDVALIDITY`), the sync stores the
new value and fetches the folder again from UID 1. Every message still there
gets a new location; the old locations stay as history. A location is
**superseded** when `l.uidvalidity <> f.uidvalidity`; queries use exactly
this expression, and the API marks such locations (`superseded`).

Counts are distinct messages, like the message lists:

- A folder count is the number of distinct messages in that folder. A
  message with an old and a new location counts once; one the server deleted
  before the renumbering (only an old location) still counts.
- An account count (`status`, `/api/status`) is the number of distinct
  messages in that account. The same bytes in INBOX and Archive count once
  in each folder but once for the account, so folder counts do not add up
  to the account count.

`ListFolderCounts` counts per folder in a subquery that reads
`message_locations_folder_sha_idx` alone. A `count(DISTINCT …)` over the
grouped join was about 20 times slower on 500,000 locations;
`TestFolderCountCost` (`MAIL_ARCHIVE_BENCH=1`) measures it.

## Storing messages: sync and import

Sync and import store a message the same way (`internal/archive/ingest.go`):
the bytes stream into the blob store while they are hashed,
`archive.BuildMeta` extracts headers (at most 1 MiB and 10,000 fields) and
the index data (body text, To and Cc, attachment names, `has_attachment`) for messages the
database does not know yet and for messages new to the saving account's
customer group (see [Messages new to the customer
group](#messages-new-to-the-customer-group)), and a folder writer commits
batches of 100 messages with their locations and the folder's last UID
(`Store.SaveBatch`).
Fields extracted in `BuildMeta` thus apply to imported mail too.

`messages.index_version` records which extraction filled a row
(`store.IndexVersion`, currently 3). Sync and import write the current
version. A migration that needs new extracted fields adds columns without
filling them; existing rows keep their lower version, and `reindex` walks
them in primary-key order, 200 per transaction, and fills them from the
stored files. Its update only touches rows below the current version, so it
never overwrites a row that a sync stored meanwhile. An advisory lock
(class `mc`) keeps a second reindex out. A later extraction bumps
`IndexVersion` and adds its fields to the same pass.

`archive.Importer` reads mbox files (`mailbox.MboxScanner`, streaming, one
line buffer per message) and Maildirs. Bytes stay as they are with one
exception, so that copies deduplicate against IMAP: if a message's first line
ends in LF only, every LF not preceded by CR becomes CRLF
(`mailbox.CRLFReader`). A message is skipped when its hash already has a
location in the folder (`LocationInFolder`, one round trip per message),
which makes a rerun add nothing.
The first import into a folder sets its `UIDVALIDITY` to the import's start
time; UIDs continue from the folder's last UID. An import holds the account's
lock with `TryLockSyncForWrite`, like a sync, and records a `sync_runs` row.

### Lookups of a save

To find the copies its messages already have, a save reads locations only
in the folders of its account or its customer group, and message rows only
of its account's store, those it holds in another store included. Of the
deletion records and the holdings it reads only those of its account, its
group and its store (pklnx/archivum#266).

- **Locations.** Five queries look for a batch's hashes in a set of folders:
  `GroupHasLocations` and `GroupAttachmentTextOK` in those of the group,
  `AccountHeldMessages` in those of the account, `LocationsInFolder` and
  `FindReceivedLocation` in one folder. Each is one scan of
  `message_locations_folder_sha_idx` over all its folders and hashes, as in
  `OfflineFiles`. The scan asks for the order (folder, hash), and
  `folderLookup` (`store.go`) switches sorts, sequential scans and JIT
  compilation off and index scans on around the query. Only that index
  gives the order without a sort, and PostgreSQL compares the number of
  disabled steps before the cost, so neither statistics nor the depth of an
  index can make another index win. `folderLookup` sets the values from
  before again after the query, so the rest of the save is planned as
  usual; after an error the rollback does. It takes two short statements
  per lookup. The check of an import, `LocationInFolder`, has no
  transaction: it sends the switching and the lookup in one batch
  (`db.LocationsInFolderAlone`), which PostgreSQL runs as one transaction,
  so the settings end with it.
- **Deletion records.** `DeletionMarksOf` reads `deletion_mark_keys` by its
  primary key (scope, account or group, hash), also in `folderLookup`,
  because PostgreSQL would read the table whole while it is small; see
  [Deleted messages per customer group](#deleted-messages-per-customer-group).
- **Holdings.** `StoreHoldingsOf` probes the primary key of
  `store_holdings` (store, hash) once per hash, however many hashes a batch
  has. The trigger functions `location_hold` and `location_release` find
  the holding of a location by the same key; they compare the row's store
  as an expression (`row_store_id + 0`), so that the index by the row
  cannot be used for it, and the number of other stores that hold the row
  does not matter.
- **Envelopes.** `FindReceivedLocation` looks an envelope up by primary key
  for each location it found.
- **Message rows.** `StoreLookup` and `MessagesWithAttachment` look a row up
  by the hash and the store together. While `messages` is only a few pages
  long, PostgreSQL may read it whole, and a connection can keep that plan
  until the next `ANALYZE` after the table has grown. The same holds for
  `store_holdings`.

`LostMessages`, which a sync asks for a [loss alert](#reconcile), is no
lookup of a save but follows the same rule: it reads the gone locations
folder by folder of the account, and looks for those messages' other
locations in the account's folders only, in `folderLookup`.

`TestFolderLookupReadsOwnFoldersOnly`,
`TestMessagesWithAttachmentReadsOwnStoresOnly`,
`TestDeletionMarksReadOwnRecordsOnly`, `TestStoreHoldingsReadOwnOnly`,
`TestLocationReadsOwnHolding` and `TestLostMessagesReadsOwnLocations` count
the rows read, `TestFolderLookupPlan` checks the plans,
`TestSavesUseFolderLookup` that these queries are sent only with the
settings of `folderLookup`, and a new query of a save that compares a hash
fails `TestSaveHashQueriesListed` until it is listed there. How PostgreSQL
compares disabled steps, and what a subquery with `OFFSET 0` keeps apart,
is the behaviour of PostgreSQL 18: these tests must pass on a new major
version before Archivum uses it.

### Deleted messages per customer group

A save does not store a message that retention or a purge deleted from its
account or its customer group, where it would already be expired
(`skipDeleted`, used by `SaveBatch`, fills, journal imports and SMTP
deliveries; #539, part 1). Every deletion writes a row of
`deletion_marks` in its transaction, before the locations go: a retention
run with every account and group that held the message, a purge with the
purged account and its group for every purged message, also one that stays
in other accounts. A group is the owner's `group_id`, 0 for accounts
without an owner. A tombstone (`deleted_messages`) that no mark references
(`tombstone_id`, unique) counts for every group: those written before
1.6.0, or by an older process after the upgrade.

The save first locks its account and owner `FOR KEY SHARE`
(`lockAccountGroup`, the same as storage usage, #397), so a move to another
group waits for it. `DeletionMarksOf` then returns the batch's hashes with
a mark of the account or the group, or a tombstone without a mark. It reads
them from `deletion_mark_keys` (`00063_deletion_mark_keys`), which has one
row per hash and account (scope 1), per hash and group (scope 2, 0 for no
owner) and per hash of a tombstone without a mark (scope 0), each with the
earliest `archived_at` of its records. Two triggers write it, so the
deletions of an older process are in it as well: `deletion_marks_keys` for
every mark, and `deleted_messages_key`, deferred to the commit, for a
tombstone that no mark of its transaction references. The table refuses
`DELETE` and `TRUNCATE`; `deletion_marks` and `deleted_messages` stay the
record, and rolling the migration back and forth fills it from them again
(`TestDeletionMarksSameAnswers`).

For the hashes found only, `GroupHasLocations` checks whether an account of
the group, the saving one included, holds a location. It reads only
locations in the group's folders ([Lookups of a save](#lookups-of-a-save)).

Measured on PostgreSQL 18 with 2 cores and 3 GB, on a machine busy with
other work (load average about 11), warm cache, pgx with its statement
cache, 100 hashes the group does not hold (medians,
`TestDeletionMarkLookupCost` with `MAIL_ARCHIVE_BENCH=1`; the lookup
includes its transaction and the switching of the plan settings):

| Folders of the group | `GroupHasLocations` per batch | `SaveBatch` of 100 marked messages (all skipped) |
|---|---|---|
| 40 | 4 ms | 69 ms |
| 400 | 12 ms | 67 ms |
| 1,500 | 30 ms | 159 ms |
| 1,500 (group 0, an import before adoption) | 37 ms | 134 ms |
| 5,000 (group 0) | 37 ms | 151 ms |

A batch without marks does no group lookup.

### Messages new to the customer group

A message new to the saving account's customer group gets the work of a
message new to the archive, whether or not another group archived the same
bytes before (#539, part 3):

- **Lookup.** Sync, fill and SMTP ask `store.Lookup.Find` as soon as the
  hash is known, for a new and an existing file alike (`archive.PutFor`,
  `archive.PutForEach`): which row of the message a save into the account
  writes into, and whether it exists already. One statement (`StoreLookup`)
  looks up the account's row, then the message row and the holding
  (`store_holdings`) by the account's store and the hash (#35, part 2). A
  sync or fill makes one `Lookup` per folder run, an SMTP delivery one per
  recipient account. It runs before the save's transaction, without its
  lock; the save checks under `lockAccountGroup` that the account still
  writes into the store the lookup used, and otherwise stores nothing
  (`ErrStoreChanged`, see [Message stores](#message-stores)). `skipDeleted`
  does not reuse the lookup's answer: it decides what is stored, under
  `lockAccountGroup`, and looks up only hashes with a deletion mark.
- **File.** For a message new to the group, `Put` synchronizes and closes
  its temporary file before it uses an existing file, as it does before it
  links a new one.
- **Parsing.** `BuildMeta` parses headers and body within the same limits
  as for a new message and keeps `Known`.
- **Row.** The save passes the parsed fields to `InsertMessage`.
  PostgreSQL computes the generated `search` vector before it finds the
  conflict and then writes nothing
  (`TestInsertConflictComputesGeneratedColumns` checks this on CI's
  PostgreSQL).
- **What still differs, not measured.** A new file gets a directory entry,
  and `syncShard` synchronizes a changed directory; for an existing file it
  synchronizes the file itself and unchanged directories. A new row writes
  its tuple, WAL, B-tree and GIN entries, where a known message is found by
  `MessageExists` and its insert writes nothing.
- `./archivum import` (also into a journal folder) and `tools/demo` always do the
  full work without a lookup (`blobstore.SyncTemp`, `BuildMeta` with
  `newToGroup` set): only the operator sees an import's timing, and group 0
  can be large before the adoption.

Measured like the table above (`TestGroupLookupCost` with
`MAIL_ARCHIVE_BENCH=1`), per batch of 100 messages the group does not
hold, with the lookups of the save path. Part 2's lookups
(`MessagesWithAttachment`, `GroupAttachmentTextOK`) are measured for known
messages that all have an attachment, part 1's (`GroupHasLocations`) for
messages that all have a deletion mark: the worst case.

| Folders of the group | Part 3: 100 × `Find` | Part 2 | Part 1, all marked | Sum without marks | Sum with marks |
|---|---|---|---|---|---|
| 40 | 34 ms | 10 ms | 8 ms | 49 ms | 61 ms |
| 400 | 55 ms | 19 ms | 19 ms | 75 ms | 102 ms |
| 1,500 | 36 ms | 21 ms | 20 ms | 53 ms | 85 ms |
| 1,500 (group 0) | 42 ms | 19 ms | 22 ms | 65 ms | 90 ms |
| 1,500 (group 0, the only group) | 46 ms | 25 ms | 26 ms | 76 ms | 115 ms |
| 5,000 (group 0) | 118 ms | 38 ms | 51 ms | 175 ms | 241 ms |

Medians of 20 batches; the other work on the machine moves single rows by a
factor of two or more. Part 3 does not depend on the number of folders. A
one-group instance pays the lookups like any other.

## Sync and concurrency

`archive.Syncer` syncs one account: it takes the account's PostgreSQL
advisory lock on a dedicated connection, records a `sync_runs` row, walks the
selected folders and commits batches of 100 messages together with the
folder's last UID. Counters are written after every batch so the UI can show
progress.

`archive.Runner` runs inside `serve`. It holds a queue of account IDs, fed by
the API (sync buttons, new accounts) and by the schedule, which every minute
queues enabled accounts whose last run started more than the interval ago.
It syncs one account at a time.

The API reports an account as *running* when any session holds its lock
(looked up in `pg_locks`), so syncs started by the command line are visible
too.

A sync writes each `.eml` file before the batch with its row commits, so for
a moment a file has no row. `verify` must not take such a file for an orphan.
The **blob lock** (advisory lock class `0x6d62`, key 0) handles this: a sync
takes it shared with `TryLockSyncForWrite`, on the connection that holds the
account lock, for the whole run. `verify` takes it exclusively, only while it
looks for orphans; a sync that starts meanwhile waits. If the lock stays busy
longer than `--lock-timeout`, `verify` skips the orphan check and exits `2`.
Deleting an account takes only the account lock, so it never waits for
`verify`. PostgreSQL drops both locks with the connection when a process dies.

While the blob lock is held exclusively (by `verify`, a deletion batch, the
sweep or a purge, in any process), at most one writer per process waits for
it with a pool connection, so reads keep working. Writers (SMTP deliveries
in `inWriteTx`, syncs, fills and imports in `TryLockSyncForWrite`) first try
the lock without waiting. If that fails, a delivery rolls its transaction
back before it wrote anything, and a sync gives back its account lock and
connection; both then wait in the process for the store's single wait slot
without a connection. The slot holder waits in PostgreSQL with the
blocking call, as before, and frees the slot once the lock is granted; when
the lock is released, the waiters follow one after the other within
milliseconds. A delivery takes the lock inside its write transaction and a
sync on its account-lock connection, as before. A sync takes the account
lock again after the wait and gives up (`ok=false`) if another session took
it meanwhile; `Filler.Run` reads the fill again under the lock, and syncs
and imports read the account again. So a parked sync holds no account
lock: `SyncingAccounts` does not report it. The web server shows its own
parked syncs and fills as `queued`, because its runners claim an account
or fill from the moment they take it off the queue until its run has
returned (`Runner.Pending`, `FillRunner.Pending`; see `loadBusy`). Its
health counts from the claim, so a sync parked behind a verify that hangs
turns stale after `StaleAfter`. A parked sync of the CLI is not shown: it
holds no lock and the web server does not know of it. The account can be
deleted meanwhile, and the CLI's "is being synced ... by another process"
can also mean that it lost that race after waiting. The sweep
takes its session connection anew for each try of the lock, so it keeps
no connection while it waits either.

## Blob durability

`blobstore.New`, `Put` and `Remove` return success only after the files and
directory entries their result depends on are synchronized with `fsync`.
Callers acknowledge nothing before that: import, sync and fill return the
error before the batch with the message's row and the folder's progress
commits, and SMTP answers `451` before any recipient transaction. An error
can still leave the result visible (a published file, a removed one); it
counts as a failure, and the retry completes it. A file being visible,
`Stat` and `Exists` say nothing about durability.

- **New** creates `messages/` and `tmp/` if needed and, on every call,
  synchronizes them, then the store root and each of its ancestors bottom up
  through `/`. It resolves symlinks in the root first, so the target's
  ancestry is synchronized, not the lexical parents of a link; `Root()`
  still returns the configured path. Every ancestor of the data directory
  must therefore be readable by the service user; one that is not fails the
  start with a message naming it. The configured path, its symlinks and, for
  a relative root, the working directory must not change while the process
  runs.
- **Put** writes into `tmp/put-*`, synchronizes and closes the file, and
  publishes it with a hard link under `messages/ab/cd/<sha256>.eml` (`.enc`
  with encryption at rest, see [Message files](#message-files)). A link
  never replaces an existing name, so of identical concurrent writers, also
  in other processes, exactly one publishes (`created`), and nobody replaces
  the file another writer is still synchronizing. Then it synchronizes
  `messages/ab/cd`, `messages/ab` and `messages`, also when they existed.
  A writer that finds the file (before or through a lost link race)
  synchronizes that file and the same directories itself before it returns
  `created=false`: the file may be what an earlier, failed call published.
  If a sweep or `verify --fix-orphans` removes the file between the lookup
  and its synchronization (SMTP puts run without the blob lock), `Put`
  publishes its own copy instead. After a failure the final file stays for
  the retry; the temporary name is removed, but not durably. With
  `SyncTempIf`, `Put` asks a predicate once the hash is known and, if it
  says so, synchronizes and closes the temporary file before it looks for
  an existing file (see [Messages new to the customer
  group](#messages-new-to-the-customer-group)); a predicate error fails the
  `Put` before anything is published.
- **Remove** unlinks the file and synchronizes its directory, also when the
  file was already gone: an earlier call may have unlinked it and failed
  before the barrier. If shard directories are missing, it synchronizes the
  nearest existing one and its ancestors through the store root; a missing
  store root is an error. `SweepBlobs` marks the removals of a page done
  only after every `Remove` succeeded, so a failure leaves them pending and
  the next sweep repeats them.

Stale temporary names in `tmp/` are possible after a crash. A name left
after publication is a second hard link to a live blob; `verify
--fix-orphans` moves it into `orphans/` as `stale_temp`, which removes only
that name, but counts its bytes among the orphans although the blob stays.

The guarantee holds on Linux, for a data directory on one local filesystem
that supports hard links and `fsync` on regular files and directories, on a
device that honours flushes. Storage without hard links or directory
`fsync` fails every write instead of falling back to weaker behaviour. A
container can only synchronize what it sees: the operator provisions the
host side of a bind mount or volume durably. File shares of Docker Desktop
(macOS, Windows) are not tested; if one lacks hard links or directory
`fsync`, deliveries get `451` and syncs fail. Other platforms build,
without a durability claim.

The tests in `internal/blobstore` and `TestSweepKeepsRemovalsUntilDurable`
prove the order of the barriers, error propagation, retries and concurrent
writers, with failures injected per store. The four caller tests
(`TestImportFailsWhenTheBlobStoreFails`, `TestSyncFailsWhenTheBlobStoreFails`,
`TestFillFailsWhenTheBlobStoreFails` and `TestReceivePutFailure`) guard the
existing error handling of import, sync, fill and SMTP; they are no
regression tests for new behaviour. None of these tests proves that data
survives a power loss. That needs a disposable VM or a fault-injecting
block device, power cuts at the publication and removal boundaries, a
restart, and a check that every acknowledged blob and every pending removal
is still there.

## Encryption at rest

`internal/blobcrypt` holds the file format, the keyring and the archive key
of encryption at rest (#392); `internal/blobstore` stores message files in
this format, and `internal/archive` (`atrest.go`) holds the start-up checks.
Encrypted backups use the same format with purpose 2 (backup, no binding):
`backup` and `seal-stream` write it through `blobcrypt.Writer`;
`unseal-stream` and `restore-dump` read it with `blobcrypt.StreamReader`,
which needs no size or random access, holds one chunk, reads one byte ahead
to tell the final chunk, and returns each chunk only after authenticating
it, so a cut stream fails before its end instead of ending cleanly.
A dump without the header is unauthenticated: `checkDumpKind`
(`cmd/archivum/backup_crypt.go`) refuses it before `pg_restore` starts
wherever the archive shows a sign of encryption at rest, unless the
operator passes `--plaintext`; under `./archivum` the holder (`--hold`) makes
this decision from the facts `./archivum` passes (`--dump-name`, `--dump-header`).
`restore-dump` then calls `archive.ReconcileRestored` (`restore.go`), which
reuses the start-up reconciliation of the keyring and `deriveFromFiles`.
Only the Go standard library is used (`crypto/aes`, `crypto/cipher` GCM,
`crypto/hkdf`, `crypto/hmac`, `crypto/rand`).

### Key hierarchy

- **Archive key (KEK):** 32 random bytes, base64, from
  `ARCHIVUM_ARCHIVE_KEY_FILE` or `ARCHIVUM_ARCHIVE_KEY` (see
  [Configuration](../reference/configuration.md#encryption-at-rest)). Never
  stored by the app. Its **fingerprint** is the first 8 bytes of
  HMAC-SHA256(KEK, `"mail-archive kek fingerprint v1"`), in hex.
- **Keyring key:** 32 random bytes per keyring. Each **slot** wraps it under
  one KEK: AES-256-GCM with the key HKDF-SHA256(KEK, no salt,
  `"mail-archive keyslot v1"`), a random 12-byte nonce, and as associated
  data `"mail-archive keyslot v1\0"` ‖ archive id (16 bytes) ‖ fingerprint
  (8 bytes).
- **Data keys (DK):** 32 random bytes each, under a random non-zero 32-bit
  id. All of them are sealed together with AES-256-GCM under
  HKDF-SHA256(keyring key, no salt, `"mail-archive keyring body v1"`), a
  random nonce, and as associated data the canonical metadata:
  `"mail-archive keyring v1\0"` ‖ archive id ‖ generation (uint64) ‖ current
  key id (uint32) ‖ slot count (uint16) ‖ per slot its fingerprint (8 bytes),
  label length (uint16), label and creation time (Unix seconds, int64), all
  big-endian. Plaintext: per data key its id (uint32) ‖ key, ascending.
- **File key:** per file HKDF-SHA256(DK, salt = the header's 32 random
  bytes, `"mail-archive blob v1"` ‖ purpose byte).

So the archive id is in every slot's associated data and the generation,
current key and slot list are in the data keys' associated data: none of
them can change without a KEK. The keyring key lets a slot be added or
removed without the other KEKs, as with LUKS keyslots. A removed KEK still
opens older copies of the keyring (backups) and so the keyring key, so after
a KEK leak a new keyring key and data key are needed, not only `remove-key`:
`encryption rekey` (below).

### Keyring file

`<data dir>/keys/keyring`, mode 0600 in a 0700 directory, JSON:

```json
{
  "format": "mail-archive keyring 1",
  "archive_id": "<32 hex digits>",
  "generation": 2,
  "current_key": 2615952247,
  "slots": [
    {"fingerprint": "<16 hex digits>", "label": "archive key",
     "created": "2026-11-04T10:00:00Z", "wrapped": "<base64: nonce ‖ sealed keyring key>"}
  ],
  "sealed": "<base64: nonce ‖ sealed data keys>"
}
```

Parsing is strict: unknown fields, trailing data, more than 16 slots or 64
data keys, a file over 64 KiB, upper-case hex, a non-UTC time or a wrapped
part of the wrong length are refused. The metadata is trusted only after a
KEK has opened the keyring. Every change increments the generation and
replaces the file atomically (temporary file in `keys/`, `fsync`, `rename`,
`fsync` of the directory); a leftover temporary file is ignored. The
commands that change it hold an exclusive `flock` on `keys/keyring.lock`
and refuse while another holds it.

The **database copy** is `blob_encryption.keyring` (below). Every command
that reads or writes message files reconciles the two copies at start, while
encryption is on or being changed (`blobcrypt.Reconcile`, revision 1, B2 and
revision 4 of the plan): both must open with the archive key and have the
same archive id; the copy with the newer generation decides the current
data key and the slots, and the data keys are the **union** of both, so a
data directory from before a rekey next to a database from after it (or the
other way round) keeps every file readable. The same data key id with other
key material in the two copies is refused. A result that differs from a
copy is written back to it: the database under a row lock, compared with the
keyring generation it read, the file under the keyring `flock`, only if it
is still the file that was read (otherwise the reconciliation starts again).
A missing file is rebuilt from the database. A copy that does not open with
the key is replaced only by a newer copy that does; a corrupt copy, the
keyring of another archive, or a key that opens neither copy refuse the
start.

### File format (STREAM-AES-256-GCM)

| Bytes | Field |
|---|---|
| 0–7 | magic `MA-ENC1\n` |
| 8 | version, `1` |
| 9 | purpose: `1` message, `2` backup |
| 10 | chunk size exponent, `16` (64 KiB) |
| 11 | reserved, `0` |
| 12–15 | data key id, uint32 big-endian, not `0` |
| 16–47 | salt, 32 random bytes |
| 48–63 | padding, `0` |

Then the chunks: each holds 64 KiB of plaintext (the last one 0 to 64 KiB)
followed by its 16-byte GCM tag. The nonce of chunk *i* is *i* as an
11-byte big-endian counter followed by a flag byte, `1` for the final chunk
and `0` otherwise. Every chunk's associated data is the 64-byte header; the
final chunk's is the header followed by the **binding**: the plaintext's
SHA-256 for a message, nothing for a backup. So a message file renamed to
another hash fails to open. The final chunk is full when the plaintext
length is a positive multiple of 64 KiB; only an empty plaintext has an
empty final chunk. A file of *n* plaintext bytes is therefore 64 + *n* + 16
× max(1, ⌈*n* / 65536⌉) bytes: 64 bytes plus 0.025 %.

A reader accepts only version 1, purposes 1 and 2, exponent 16, a non-zero
key id and zero reserved and padding bytes, before it allocates anything.
It derives the chunk count from the file size, refuses an empty final chunk
after a full one, and authenticates the final chunk on open, so the size
and the binding are proven before the first read. Every other chunk is
authenticated when it is read. Truncation, a dropped, reordered or appended
chunk, trailing bytes, any flipped header bit, another data key and
another binding are all refused (`ErrCorrupt`); a header naming a data key
the keyring lacks is `ErrUnknownKey`. A negative size, or one beyond the
largest whole number of chunks an int64 holds, is refused before any
arithmetic. The reader gives `Read`, `Seek`, `ReadAt` and `Size` with one
64 KiB buffer behind a mutex, so one reader can be shared between
goroutines (`TestReaderConcurrent`).

The known-answer vectors in `internal/blobcrypt/testdata` freeze the file
and the keyring formats; their keys are derived from public labels in the
test. `TestSpecByHand` rebuilds a file from the primitives as written here.
`FuzzOpen` feeds crafted headers and sizes.

**Cost** (benchmarks, one core of the CI-class Xeon): encrypting with
SHA-256 at the same time, as a writer does, runs at about 1.2–1.35 GB/s,
0.06 ms for a 75 KB message; decrypting at the same speed. Each open stream
holds about 75 KiB (one chunk buffer plus the cipher state), independent of
the file size, well inside the 4 GB / 2 core budget.

### Message files

The identity of a message stays the SHA-256 of its plaintext (database,
URLs, API, audit log, attestations); only the file name changes. With
encryption on, `blobstore.Put` encrypts while it hashes, under the
keyring's current data key, into `tmp/` (only ciphertext there), and binds
the final chunk to the hash; the file is `messages/ab/cd/<sha256>.enc`.
`stored_path` is informational and not rewritten; no reader opens a file by
it. Every reader opens a message by its hash through
`blobstore.OpenMessage`, which tries `.enc`, `.eml`, then `.enc` again (a
conversion between two lookups) and returns the plaintext as an
`io.ReadSeeker` and `io.ReaderAt` with its size, so `http.ServeContent`
serves byte ranges of `/raw` from an encrypted file. `Exists` and `Remove`
handle both forms (`Remove` unlinks both, with the same barriers); `Walk`
reports `Entry.Encrypted`.

`Put` never deduplicates onto a file of the other form, or onto an `.enc`
whose header is invalid or names a data key the keyring lacks (such as one
left by a writer of an older keyring): such a file counts as absent. Its
own copy is published, read back in full and hash-checked, and only then is
the `.eml` (or, with encryption off, the `.enc`) unlinked; an unusable
`.enc` is replaced by an atomic `rename` of the checked copy, followed by
the shard barrier. So is an existing file that fails the read-back (an
`.enc` with a valid header and a damaged body next to its `.eml`); the
other form is unlinked only after that. `created` is false in all these
cases: the message was there.
A crash between the publication and the unlink leaves both forms; readers
prefer `.enc`, verify reports the `.eml` as `plaintext`, and the next `Put`
of the message (or `encryption enable`) removes it.

### State and writers

`blob_encryption` (migration 00037) has at most one row; no row, or state
`off`, is off. `state` is `off`, `on` or a transitional state of an offline
conversion (`encrypting`, `decrypting`, `rekeying`; maintainer decision 5).
`generation` increases with every state or current-key change and never
repeats: turning encryption off keeps the row with state `off` and the next
generation, so a writer that pinned a generation before a `disable` and an
`enable` cannot match the new one. The row also holds the database copy of
the keyring and the cursor and counters of a conversion. Its `Down` refuses
while the state is not `off`.

A **writer** is a process that can write message files: `serve` (with the
SMTP receiver), `worker`, `sync`, `import` (also `--journal`), `account
fill` and `reindex`. At start (`archive.OpenAtRest`) it

1. takes the **writers lock** shared (advisory lock class `0x6d77`, key 0)
   on a connection of its own outside the pool, with
   `idle_session_timeout = 0`, the `ForMigrations` keepalives and
   connection check, and `application_name`
   `mail-archive writer <command>`. While an encryption command holds it exclusively, the writer
   refuses and names the holder;
2. reads the state. In a transitional state it refuses ("run
   `encryption enable|disable|rekey` to finish it"). Off with a keyring
   file, it looks for an `.enc` file on disk (a dump from before `enable`
   restored next to newer files): if it finds one, it records `encrypting`
   with the file as the database copy, and refuses; otherwise it records
   `off` with the file as the copy, at generation 0 like no row, so that
   writers already running keep going. A later start walks again only when
   the keyring file's id or generation differs from that copy (part 3's
   `enable` therefore writes the keyring file with a new generation before
   it encrypts the first file); with an unchanged keyring, a start reads
   the small keyring file and no directory of `messages/`;
3. with a row, needs the archive key, reconciles the keyring and, with
   `on`, makes its blob store encrypt;
4. pins the generation (`Store.PinBlobGeneration`) and watches the lock
   connection (a check every 10 s that the session still holds the lock).

A session advisory lock ends with its session, not with its process
(postgres restart, `pg_terminate_backend`, a network blip, a pooler
recycling its connection), so the writer must not outlive it: when the
check fails, the root context is cancelled with a cause and the process
exits non-zero, and Compose restarts it under the start-up rules. The
window until the next check is closed by the generation: every transaction
that inserts messages (`saveBatch` for sync and import, `saveIntoJournal`
for fills and journal imports, `ReceiveMessage` for SMTP) reads
`blob_encryption.generation` first and fails with `ErrBlobStateChanged`
on a difference (SMTP answers 451, sync records a failed run); the process
then stops the same way (final plan review, point 1). The encryption
commands `enable` and `disable` take the writers lock exclusively with a
try-lock (`Store.TryLockWritersExclusive`) and name the writers they find
by `application_name`.

Readers (`export`, also `export --format gobd`) need the key whenever a row exists; `verify` starts
without it, checks the attestations (database only) and then stops with the
reason. With encryption off, a configured key that opens the keyring file
still reads `.enc` files left over.

**Cost** (`go test -bench . -cpu 2 ./internal/blobstore/`, 75 KB
messages, on the development container's Xeon and disk, limited to two
cores as on the target hardware): a `Put` takes 1.27 ms encrypted
against 0.95 ms plaintext, fsync barriers included, and holds 78 KiB
instead of 4 KiB while it runs (one chunk buffer); reading a message
through `OpenMessage` takes 34 µs against 8 µs and holds 76 KiB per open
message. One extra query per inserting transaction reads the generation.
At the archive's rates (one sync batch at a time per account, SMTP
deliveries one by one) this stays far inside 4 GB and 2 cores; 100
messages open at once in the web server hold about 7.5 MiB.

### Offline conversion

`encryption enable` and `disable` (`archive.Enable`, `archive.Disable`)
convert the existing files in the foreground while no writer runs
(maintainer decision 5). They take the writers lock exclusively and the
blob lock exclusively, both with a try-lock, and refuse otherwise; then
the keyring lock for the rest of the run.

- **Start.** From off, `enable` writes the keyring file with a new
  generation (`Keyring.NextGeneration`; a database copy recorded off with
  the same archive id is merged in first) and only then records
  `encrypting` with it as the database copy (`SetBlobEncryption`, which
  continues the generation of the off row). So a dump recorded off,
  restored next to files `enable` encrypted later, no longer matches the
  keyring file, and the next writer walks `messages/` and derives
  `encrypting`. In any other state the copies are reconciled as at a
  writer's start; a change of direction (`on` or `encrypting` to
  `decrypting`, `decrypting` to `encrypting`) sets the new state, which
  increments the generation and resets the cursor.
- **Passes.** A pass walks `messages/` in hash order
  (`Store.MessagesAfter`, shard directories before the cursor unread) and
  then `orphans/` in `WalkDir` order (`Store.OrphansAfter`). A batch ends
  after 200 files or 256 MiB; `Conversion.Commit` then synchronizes the
  touched directories, unlinks the sources, synchronizes them again, and
  the cursor (the last hash, or a path below `orphans/`), `files_done` and
  `files_corrupt` are saved, guarded by the generation. A run resumes from
  the cursor; the terminal state (`FinishBlobEncryption` to `on`,
  `ClearBlobEncryption` to `off`) is set only after a pass that started
  from the beginning and converted nothing, so a resumed run always ends
  with a full pass.
- **One file** (`Conversion.Message`, `Orphan`): if the target form exists
  and reads back to the hash, the source is queued for unlinking. Otherwise
  the source is converted into `tmp/` while it is hashed (and decrypted
  with its binding checked), synchronized, read back in full, and linked
  under the target name (never replacing a file); a damaged target form is
  replaced by an atomic `rename` instead. A source that fails its hash or
  its authentication is `corrupt`: a plaintext one stays in place (never
  encrypted, coordinator decision 5), an encrypted one is moved by
  `disable` to `orphans/<time>/`, so that no `.enc` in `messages/` can make
  a later start derive `encrypting`. Files below `orphans/` keep their
  directory: `<sha256>.eml` becomes `<sha256>.enc` and back, any other file
  (a leftover of `tmp/`) `<sha256 of its content>.enc`, so `decrypt` opens
  each by its name.
- **`tmp/`.** Under the exclusive writers lock no `Put` can own a file
  in `tmp/`, so at the start of every run, also one that finds the state
  already final, every file there is moved to `orphans/<time>/tmp/`
  (`Store.MoveTempAside`) and converted with the orphans; with the state
  already `on`, `enable` encrypts just those. The `StaleTempAge` rule of
  verify protects writes in progress and does not apply offline.
- **Lock loss.** The run watches its writers lock connection as a writer
  does (`WritersLock.Watch`); a failed check cancels the run, which stops
  at the next file and returns `ErrWritersLockLost`. The keyring lock is
  taken before the state changes, and the terminal state is set only at
  the generation the run worked at (`FinishBlobEncryption`,
  `FinishBlobDecryption`). `disable` on a recorded off first derives the
  state from the files, as a writer start does, but always walks
  `messages/`, also when the keyring file matches the database copy: an
  encrypted file put back from `orphans/` is found and decrypted.
- **Progress.** The percentage is the cursor's first four hex digits ÷
  65536 (100 % in `orphans/`); the command prints it with files per second
  and the time left of the pass, and `status` shows it from the row.

Crash safety: before a target form is linked, the source is untouched;
between the link and the unlink both forms exist, and the rerun reads the
target form back before it unlinks the source; after the unlink and before
the cursor is saved, the rerun finds only the target form. **Cost**
(`TestConvertGate`, 50 KB files, two cores): 186–733 files/s on the
development container, bound by `fsync`; 0.2–0.8 of a core; the resident
set grows by 3–7 MiB, up to 17 MiB on a very fast disk (one 64 KiB chunk buffer, the copy buffer, at most
200 paths per batch); extra disk space at most one batch.

### Key changes and rekey (part 5)

`encryption add-key`, `remove-key` and `rotate-key` (`archive.ChangeKeyring`)
hold the writers lock **shared**, so no offline conversion runs meanwhile
while writers may keep running, and the keyring `flock`. Before the change
they reconcile the file with the database copy as a writer does at start
(off: the file merged with the copy an off row recorded, which is not
written, so that the next writer still compares it with the file); then
they write the database copy (compare-and-swap on its keyring generation)
and the file. Without that, a key added to a file restored from an older
backup would lose its slot to the newer database copy at the next start
(coordinator note on #437). None of them changes the current data key, so
the generation, which running writers pinned, stays.

`rotate-key` writes a new KEK (key file first, then the keyring) and
replaces one slot with one for it (`Keyring.ReplaceSlot`), under the
**existing** keyring key: the configured KEK's, or the one `--replace`
names (a lost archive key's, while a recovery key is configured). The new
slot is always labelled `archive key`, never inheriting the replaced
label; every other slot and the data keys stay, so no file changes
(coordinator decision on #437, 6640615690; review round 2 of #519). A new
keyring key there would protect nothing: `rotate-key` adds no data key, so
a replaced KEK with an older keyring copy can only reach data keys the
current keyring holds anyway. It does not help after a leak; `rekey` does.

A new **keyring key** (`Keyring.Rewrap`, `rekey` only) is wrapped for the
keys at hand only: the slots kept must be proven by their KEK (it unwraps
the slot to the current keyring key), so every other slot is dropped.

`encryption rekey` (`archive.Rekey`) runs offline like `enable`, with the
same locks, cursor, batches, generation guard and clean-pass rule:

1. From `on`, after reconciling the copies, it adds a new current data key
   and a new keyring key for the configured KEK, the kept keys and a new
   recovery key, and records the database copy with the state `rekeying`
   in one statement (`StartBlobRekey`, compare-and-swap on the keyring
   generation). The new recovery key is shown right then
   (`RekeyOptions.ShowRecoveryKey`), before the file is written and before
   any file is converted: the old recovery slots are already gone, so a run
   killed later must not leave the operator without one. Then it writes the
   file. A resumed run lists the slots and points to `add-key`. A KEK whose slot was removed before
   opens neither the new keyring nor its new data key, whatever older copy
   it has (coordinator decision on #437).
2. Each file whose header names another data key is decrypted and
   re-encrypted into `tmp/`, synchronized, read back with its hash checked,
   and renamed over the old file (`blobstore.NewRekey`); the directory is
   synchronized at the end of the batch, before the cursor moves on. There
   is never an unlink followed by a link, and the old key stays in the
   keyring, so a crash leaves a readable file and the rerun completes it.
   A plaintext straggler is encrypted as by `enable`. A file that cannot be
   decrypted stays and keeps its key named.
3. After a pass from the start that converted nothing, the data keys that
   no header in that pass named are deleted (`DeleteDataKeys`): first from
   the file, then from the database copy together with the state `on`
   (`FinishBlobRekey`). Interrupted in between, the state stays `rekeying`;
   the rerun's reconciliation brings the key back (union) and the next
   clean pass deletes it again. The other order would leave the state `on`
   with the key in the file, and the union would keep it for good.

### Commands

`encryption keygen` and `status`, and `decrypt`, need no database (see the
[command line](../reference/cli.md#encryption)).
`decrypt` recovers a file with the KEK and the keyring alone, from a copy of
`data/` or a backup.

## Content encryption

Content encryption per account (#22) keeps the content of an encrypted
account's message rows, attachment texts and envelopes in PostgreSQL only
sealed. This section has what part 1a (pklnx/archivum#69) builds: the
format, the content keys and the schema; what part 1b
(pklnx/archivum#70) builds: the search tokens and tags, and the write
paths; what part 1c (pklnx/archivum#71) builds: the readers; and what
part 2 (pklnx/archivum#50) builds: search, snippets, conversations and
legal holds on the tokens and tags; and what part 3a (pklnx/archivum#109)
builds: the switch of an account on and off and the background
conversion ([The switch](#the-switch)); and what part 3b
(pklnx/archivum#110) builds: the rights of the switch, the group default
and lock, the rotation of the content key and the API
([Rights, group settings and rotation](#rights-group-settings-and-rotation));
and what part 3c (pklnx/archivum#111) builds: the web UI and the demo
([Web UI and demo](#web-ui-and-demo)).
`internal/contentcrypt` holds the format, the key wrapping and the token and
tag functions (Go standard library only), `internal/archive`
(`content_keys.go`) the keys at start, `internal/store` (`content_write.go`,
`content_record.go`) the write paths, (`content_read.go`) the readers,
(`content_search.go`) search and conversations and (`content_holds.go`) the
legal holds, and migration `00053_content_encryption` the schema.

### Content keys

- **Content key:** 32 random bytes, one per instance at a time (maintainer
  decision 4 on #22), in `content_keys (id, data_key_id, wrapped,
  created_at, retired_at)`. `id` is a positive `SMALLINT`; the current key
  is the newest one not retired. A key is created when the first account is
  switched on (part 3; `archive.EnsureContentKey`), under the content keys'
  table lock (`SHARE ROW EXCLUSIVE`), which creating, rewrapping and
  retiring take, so two callers never both create one. Ids are never
  reused. The same transactions change the form of users' own tags and
  notes ([Tags and notes](#tags-and-notes)).
- **Wrap:** AES-256-GCM under HKDF-SHA256(data key, no salt,
  `"keepia-archive content key wrap v1"`), a random 12-byte nonce, and as
  associated data `"keepia-archive content key wrap v1\0"` ‖ archive id
  (16 bytes) ‖ content key id (uint16) ‖ data key id (uint32), big-endian.
  `wrapped` is nonce ‖ sealed key ‖ tag (60 bytes); `data_key_id` names the
  data key of encryption at rest it is wrapped under. So a wrapped key opens
  only with that data key of that archive, under its own id.
- **Seal key:** HKDF-SHA256(content key, no salt,
  `"keepia-archive content seal key v1"`). The token key and the tag key of
  search the same way with `"keepia-archive content token key v1"` and
  `"keepia-archive content tag key v1"` ([Tokens and tags](#tokens-and-tags)).
- **Rows** are never deleted (trigger `content_keys_guard`, and
  `refuse_change` on `TRUNCATE`): a sealed value names its key by id. Only
  the wrapping changes, and a key once retired stays retired; retiring
  clears `wrapped` and `data_key_id` (CHECKs). Rotation: `rekey` creates a
  new content key and the job reseals the rows under it; an old key is
  retired once no row names it (part 3b, below).

**At start.** Every command that reads or writes mail content or matches
legal holds unwraps every live content key with the keyring the archive key
opened (`AtRestOptions.ContentKeys`, `archive.OpenContentKeys`): those that
open the message files (`openArchiveBlobs`: `serve`, `worker`, `sync`,
`import`, `fill` with a source, `reindex`, `verify`, `export` and the GoBD
export), and `hold add`, `retention preview`, `show` and `confirm`,
`account purge` and `fill NAME` (the list), which read no file
(`openContentKeys`: the reader role without a blob store, so they hold no
writers lock and run beside `serve`, and they need the archive key while
encryption at rest is on, as `export` does). Each opens them before it
changes anything: `retention confirm` before it confirms the run, `hold add`
before it adds the hold, `account purge` before its preview. `retention
confirm` and `account purge` delete rows, not files (the sweep removes the
files later), so the reader role fits them too. A key that does not unwrap
(its data key is not in the keyring, or another key or archive) refuses the
start with exit code 4 (`ContentKeyError`), naming the content key's id and
the data key's id, never a key. `verify` without the archive key starts
without them (it reports the missing key, as for files). `backup` does not
open them (`openArchiveFiles`): a dump holds `content_keys` wrapped, beside
the keyring copy of its time, and a backup is never refused for a content
key.

**`encryption rekey`** wraps every live content key under the new current
data key in one transaction, at the end of the rekey and before it deletes
any old data key (`finishRekey`, `store.RekeyContentKeys`): the rewrap
commits first, so no content key is ever left under a deleted data key.
Since part 3b the same transaction first creates a new content key under
the new data key and queues the reseal of every encrypted account, and
retires the old keys no row names. A content key that does not
unwrap stops the rekey before the deletion. `add-key`, `remove-key` and
`rotate-key` change slots only and leave the content keys alone. The
keyring union of the reconciliation (above) keeps an old data key while
either copy has it, so a database from before a rekey next to a data
directory from after it still opens its content keys.

**`encryption disable`** (`convertArchive`, before anything changes) refuses
while an account's `content_encryption` is not `off` or a sealed value
exists in any of the three tables (`store.ContentInUseError`, naming the
accounts with their owners and states, and the tables); otherwise it
retires every live content key in the same transaction, under the content
keys' lock. Part 3b adds the groups whose encryption default is on
(`ContentInUseError.Groups`); the check runs first without changing
anything (`CheckContentUnused`), and the keys are retired only after the
archive key opened the keyring. Users' own tags and notes are no reason to
refuse: they are opened in that transaction.

### Sealed values

```
version (1) ‖ content key id (2) ‖ salt (16) ‖ ciphertext ‖ GCM tag (16)
```

35 bytes of overhead. Version 1 is `crypt_version` 1 of the row; 0 is
plaintext. The value key is HKDF-SHA256(seal key, salt =
the 16 random bytes, `"keepia-archive content v1"` ‖ binding); every value
has its own key, so the nonce is twelve zero bytes and no limit on random
nonces applies. The associated data is the 19 header bytes ‖ binding.

**Binding,** canonical: `"keepia-archive content binding v1\0"` ‖ table
length (1 byte) ‖ table ‖ column length (1 byte) ‖ column ‖ then

- `messages`: store id (int64) ‖ SHA-256 (32 bytes);
- `attachment_texts`: store id ‖ SHA-256 ‖ part index (int32);
- `envelopes`: location id (int64);
- `message_annotations`: user id (int64) ‖ SHA-256;

and last the `crypt_version` (1 byte), all big-endian. A value copied to
another row, column, store, part, location, user or table does not open
(`contentcrypt.ErrUnreadable`). Rows and attachment texts are bound to
their store, which a sealed row never leaves (trigger below); envelopes to
their location, because a location can change store (the separation of
#35), and a location with a sealed envelope never does. Errors name the
table, column, row or location and the content key id, never content.

### Schema (`00053_content_encryption`)

- `accounts.content_encryption`: `off` (default), `enabling`, `on`,
  `disabling`.
- `messages`: `crypt_version` (default 0), `crypt_key_id`, `sealed_meta`
  (subject, addresses, attachment names, Message-ID, In-Reply-To,
  References, thread ID and a preview), `sealed_body`, `tokens`, `id_tag`,
  `in_reply_to_tag`, `reference_tags`, `thread_tag`. `attachment_texts`:
  `crypt_version`, `crypt_key_id`, `sealed` (file name and text), `tokens`.
  `envelopes`: `crypt_version`, `crypt_key_id`, `sealed` (MAIL FROM,
  RCPT TO, HELO), `rcpt_tokens`; `mail_from`, `rcpt_to` and `rcpt_text`
  are nullable.
- One CHECK per table (`*_crypt_form_check`) says what each form holds:
  version 0 has every new column NULL (and for attachment texts the rule of
  00033 on `body_text`); version 1 has its key id, sealed value and tokens,
  and every plaintext content column NULL, `''` or `'{}'`. Any other
  version is refused. So the generated `search` column of a sealed row is
  empty and the trigram indexes hold nothing of it.
- Partial indexes `WHERE crypt_version > 0`, empty until an account is
  switched on: GIN on `tokens` (messages and attachment texts) and
  `rcpt_tokens`, B-trees on `id_tag`, `in_reply_to_tag` and `crypt_key_id`
  (each table), GIN on `reference_tags`. `messages_thread_idx` is rebuilt on
  `COALESCE(thread_id, thread_tag, sha256)` (see [Conversations](#conversations)).
- **Triggers** (`content_row_guard` on messages and attachment texts,
  `envelopes_content_guard`, `message_locations_content_guard`):
  - a sealed row only in an account's own store (`message_stores.account_id`
    set; a store's account never changes), for an envelope the store of its
    location;
  - plaintext refused in the store of an account whose content encryption is
    `on` (`content_store_on`), in all three tables, also a sealed row turned
    back into plaintext;
  - no store change of a sealed message row or attachment text (also through
    the cascade of a row's move), and none of a location whose envelope is
    sealed.

  `content_store_on` locks the account `FOR KEY SHARE`. That conflicts with
  the `FOR UPDATE` that the end of a switch takes before it records `on`
  (part 3), so a plaintext write either commits before the switch reads
  the store, which then is not all sealed, or waits and then sees `on`.
  Every writer takes that lock itself before it locks or writes a row of
  the store (saves through `lockAccountGroup`, the others through
  `LockStoreAccounts`; [Write paths](#write-paths)), so the trigger finds it
  held and never takes it after a row lock: a purge locks the account
  `FOR UPDATE` and then its rows, and a writer that locked a row first
  would deadlock with it (40P01, found in the reviews of #72 and fixed in
  part 1b). `envelopes_content_guard` locks the location `FOR SHARE`,
  which conflicts with an update of its store: a store change commits first
  and the envelope sees the new store, or it waits and then finds the sealed
  envelope. Each trigger costs a primary key probe or two per written row.
- `account_store_for(owner, account, encrypted)` replaces the function of
  00048: an encrypted account (`content_encryption` not `off` at insert)
  never goes onto a group store; it still enters its owner's group
  (`customer_group_entry`), which fixes the group's setting.
- Down refuses while a sealed row, a content key or an account that is not
  `off` exists, and restores the schema of 00052 exactly.

### Sealed records

The plaintext of a sealed value is a record: a version byte (1), then its
items in a fixed order, a string as its length (uvarint) and its bytes, a
list as its count (uvarint) and its strings, a flag as one byte (0 or 1).

- `messages.sealed_meta`: subject, From, To, Cc (strings), the attachment
  names (list), Message-ID, In-Reply-To (strings), References (list),
  thread ID, and the preview: the first 240 characters of the body, which
  lists show without a query. `sealed_body` is the body text itself, NULL
  when it is empty.
- `attachment_texts.sealed`: the file name, whether there is text (flag:
  the statuses `ok` and `truncated`), the text.
- `envelopes.sealed`: MAIL FROM, the recipients (list), HELO.

### Tokens and tags

- **Token:** `base32(HMAC-SHA256(token key, field ‖ 0 ‖ word)[:8])`, 13
  characters of the lower-case alphabet `a`–`z`, `2`–`7`, no padding; a
  row's tokens go into `tokens` (`rcpt_tokens` for envelopes) as a
  `tsvector` without positions or weights. Fields:
  - `t`, full text: the lexemes PostgreSQL computes for the generated
    `search` columns (subject in `simple`, `german` and `english`, sender in
    `simple`, body in all three; for an attachment text its text in all
    three), in one statement per batch (`ContentLexemes`) that stores
    nothing and writes no temporary file (it streams: no sort, no
    materialised set), at a cost linear in the texts of the batch;
  - `s` subject, `f` From, `r` To and Cc, `a` attachment file names, `e`
    envelope recipients: each word, lower-cased and split at every
    character that is not a letter or a digit, gives a token for every
    prefix of 3 to 24 characters, a word shorter than 3 its own token.
- **At most 80,659 tokens per row** (`maxTokens`), what a `tsvector` holds.
  Beyond that `tokenSet.list` leaves out the longest, words of the text
  before those of the short fields, and adds the token of `termsLeftOut`.
  The sealed text stays whole.
- **Tag:** `hex(HMAC-SHA256(tag key, "msgid" ‖ 0 ‖ id)[:16])` for the
  Message-ID (`id_tag`), In-Reply-To (`in_reply_to_tag`), each reference
  (`reference_tags`, in order) and the thread ID (`thread_tag`); NULL for an
  empty one. One function for all four, so equality across the columns
  holds as on plaintext.
- **Address tag:** `hex(HMAC-SHA256(tag key, "addr" ‖ 0 ‖ address)[:16])`
  for each address key of a sealed envelope (`addr_keys`, see
  [Envelope address keys](#envelope-address-keys)). Its own domain, so an
  address tag never equals a Message-ID tag (`Indexer.AddressTag`).
- Tokens and tags are under the content key the row is sealed with
  (`crypt_key_id`), the current one when it is written.

### Write paths

Every writer of `messages`, `attachment_texts` and `envelopes` decides the
form of what it writes itself and writes either the plaintext columns or
the sealed values with their tokens and tags (`internal/store`,
`content_write.go`). The form CHECKs and the triggers only back that
decision: PostgreSQL quotes a refused row in its own log.

- **New message rows** (`SaveBatch` for sync and import, `saveIntoJournal`
  for fills and the journal import, `ReceiveMessage` for SMTP and the
  Exchange import): sealed if and only if
  the row goes into the account store of an account whose content
  encryption is `enabling` or `on`, read under the account's lock
  (`lockAccountGroup`, which a switch's `FOR UPDATE` conflicts with).
  Whether the store is the account's own is read in a second statement
  after the lock: a lock statement that joins `message_stores` returns no
  row after waiting for a switch that changed `store_id`, and a subquery
  in it reads the snapshot from before the wait. A save that reuses a held row of a group store or a retired store inserts
  no row. One statement per batch computes the lexemes of its sealed rows.
- **Attachment texts** (`SaveAttachmentTexts`): the account of the row's
  store `FOR KEY SHARE`, the locations, then the message row `FOR SHARE`;
  the texts take the row's form.
- **Reindex** (`SetIndexData`): the accounts of the batch's account stores
  `FOR KEY SHARE`, then each row `FOR NO KEY UPDATE`; a sealed row's
  `sealed_meta` is opened, its index fields replaced, and it is sealed
  again under the current key with new tokens and tags.
- **Envelopes** (`ReceiveMessage`): the account of the location's store
  `FOR KEY SHARE`, the location `FOR SHARE`, then the message row it is on
  `FOR SHARE` (`LockLocationRow`); the envelope takes the row's form. An
  SMTP retry merges its recipients into the envelope: a sealed one is
  opened, merged and sealed again; one on a group store's plaintext row
  stays plaintext, also when the account is enabling. Every envelope
  writer sets `addr_keys` in the envelope's form (see
  [Envelope address keys](#envelope-address-keys)).
- A conversion of a row (part 3) holds it `FOR UPDATE` while it converts
  the row with its dependants, so each dependant either writes before and
  is converted with it, or waits and writes in the new form.
- Without the content keys (`Store.SetContentKeys`, from
  `archive.OpenAtRest`), a write that has to seal fails with
  `content keys are not open` and stores nothing: a sync or import run
  stops, an SMTP delivery gets 451.

### Readers

Every reader of message rows and envelopes except search shows a sealed
row as its plaintext form: its query returns `crypt_version` and the sealed
value beside the plaintext columns, and Go opens the value of each row it
returns (`internal/store`, `content_read.go`). A plaintext row is shown as
before.

| Reader | What it opens |
|---|---|
| List rows (`SearchMessages`, `SearchThreads`) | subject and From; without a query the preview is the snippet, as the first 240 characters of a plaintext body are; with a query the body, or the matching attachment text and its file name, for the snippet ([Search and holds on tokens](#search-and-holds-on-tokens)) |
| Message view (`GetMessageSummary`) and its locations (`ListLocations`) | subject, From, Message-ID, In-Reply-To; each envelope, bound to its location |
| Conversation rows (`ListConversation`) | subject and From; the opened message gives the keys the members are found by, in both forms ([Search and holds on tokens](#search-and-holds-on-tokens)) |
| Audit log subjects (the four `ListAuditEntries*` queries, `AuditSubjects`) | the subject |
| GoBD export (`GoBDMessages`, `GoBDLocations`) | the fields of `messages.csv`; the envelope of `locations.csv`. The export is plaintext, format v1 unchanged |
| Deletion review (`DeletionCandidateDetails`, web and `retention show`) | subject and From |
| Fill matching (`JournaledMatchCandidates`, `FillImported`, `FirstReceived`) | Message-ID, From and subject; a sealed row is found by the tag of its Message-ID under every open content key, and kept only if its opened Message-ID is one asked for |
| `GetMessage` (the attachment worker) | Message-ID, subject, From |
| SMTP retry merge (`mergeRecipients`, part 1b) | the envelope; recipients are merged as opened values |
| `AttachmentTextSearchable` | nothing: a sealed text of status `ok` or `truncated` counts as searchable |

- **Without the content keys** a reader that meets a sealed value fails
  with `content keys are not open` (`contentcrypt.ErrKeysNotOpen`); it
  never skips the row or shows a field empty. Fill matching cannot compute
  tags without the keys: it fails when the account's content encryption
  is not `off`, since its rows may then be sealed. Errors name the table,
  column and row or location of a value, never its content.
- **Thread keys.** A sealed row's thread key is the tag of its thread ID
  (`COALESCE(thread_id, thread_tag, sha256)`), which the message view, the
  thread rows and the thread filter use alike; the thread ID itself is not
  shown.
- **Cost.** A page of list rows opens at most 500 `sealed_meta` values of
  a few hundred bytes each (HKDF, AES-GCM and the record). Measured on one
  core of an Apple M4: 0.7 ms per page of 500, and 2.1 MiB allocated for a
  moment (about 4 KiB per row, freed with the page); on the target's
  slower cores two to three times the time, within its 4 GB and 2 cores.
  The other readers open one value per returned row, at most a page of
  1,000 (GoBD) at a time.

### Search and holds on tokens

Every search predicate on a content column has two arms (`search.sql`, the
four filter copies, which `TestSearchFilterCopies` keeps equal; the
attachment and envelope matches in `attachments.sql` and `search.sql`): a
plaintext arm guarded by `crypt_version = 0`, as before, and a token arm
guarded by `crypt_version > 0`, which uses the partial indexes of the sealed
rows. A sealed row has an empty `search` vector and NULL short fields, so
without the guard a negated query (`q=-foo`) would match every sealed row
through the plaintext arm. Both arms run in one statement, so a scope with
encrypted and plaintext accounts, or a store during a conversion, lists each
message once (the copy #35's collapse picks) and matches each row in its
own form.

- **Full text.** Only when the scope holds an account whose content
  encryption is not `off`, one statement (`SearchTokenInput`) returns that
  fact and `websearch_to_tsquery` of the query in `simple`, `german` and
  `english` as text. Go parses each (`content_search.go`; PostgreSQL's
  precedence: `!`, then `<->` and `<N>`, then `&`, then `|`), maps every
  lexeme to its `t` token and turns a phrase into all its words, since
  tokens have no positions; the three are joined by OR, as the plaintext arm
  joins them. Without the content keys such a search fails with
  `content keys are not open` rather than missing the sealed rows.
- **One query per content key.** Tokens differ per key, and a row is
  matched by the query of its own key (`query_key_tokens`, picked with
  `array_position(token_keys, crypt_key_id)`): the OR of all keys' queries
  would let `!t₂(foo)` match a row under key 1 that holds foo. That OR
  (`query_tokens`) is still the first condition, a necessary one, so the
  GIN index finds the candidates. Rows under every live key are found by
  one query, which a rotation (part 3) needs.
- **Short fields.** The substring arm of `q` (subject and From) and
  `from:`, `to:` and `attachment:` take the words of the value, split and
  lower-cased as the writers split them, each cut to its first 24
  characters (the longest prefix token): every word must be a token of the
  field (`s` or `f`, `f`, `r` and `e`, `a`), a word or a word prefix of at
  least 3 characters. Infixes are not found. A query with a negation has no
  substring arm on sealed rows: `-foo` would otherwise list the rows with
  foo in the subject.
- **Attachment texts.** Their token arm is guarded by
  `status IN ('ok', 'truncated')` instead of `body_text IS NOT NULL`, which
  is NULL for every sealed text: a failed extraction has only the file
  name's `a` tokens, and a negation would match it.
- **Snippets.** With a query, `SearchMessages` and `SearchThreads` return
  `sealed_body` of the sealed rows on the page; Go opens the bodies, and the
  texts of sealed attachments that `AttachmentSnippets` returns with their
  sealed values, and one statement (`Headlines`) runs `ts_headline` over
  them as parameters, with the marks of the plaintext snippets. Nothing is
  stored or logged.
- **Threads and conversations.** The thread key is
  `COALESCE(thread_id, thread_tag, sha256)`. `GetConversation` opens the
  message it is shown for and passes its keys: its thread ID (or hash),
  Message-ID and In-Reply-To in plaintext for plaintext rows, and their tags
  under every open content key for sealed rows. So a conversation is found
  across both forms and across keys; the grouped list shows such a
  conversation as two threads, since its rows have two thread keys.
- **Fill matching** finds sealed rows by the tags of the Message-IDs under
  every open content key (part 1c). Sealed copies stay apart by their rows,
  so `JournaledMatchCandidates` takes at most 3 sealed copies per tag and
  Date before its limit, and many copies of one message cannot crowd out
  another's candidate (a crowded candidate would be a duplicate import,
  never a gap). With only an older key open, rows under a newer key are not
  found; part 3's `rekey` has to keep every key open.

**What a legal hold keeps** does not depend on its filter. Every deletion
(`InsertDeletionCandidates`, `DeletableOf`, `PurgeHolds`, `PurgeHeldOf`) and
the check that archives a deleted message again (`SkipRearchive`) calls
`location_held` without the message's hash, which counts every filter as
matched, and with the period widened by a day at each end; a message without
a readable Date is inside. The stored matches (`legal_hold_messages`) decide
the hold's number, the mark and the export, and they are all that the
database trigger (`message_locations_retention_guard`) knows. A new deletion
path must use the same rule. A purge checks the holds over the whole account
once before its first batch (`CheckPurgeHolds`), so a hold stops it before
anything is deleted.

**The matches of legal holds** are never narrowed by encryption (`content_holds.go`).
`matchFilterHolds` builds each hold's scope as before (`holdScope`: the
owners' own accounts through `OwnerScope`, `Only` for an account hold,
`WithoutEnvelopes`), runs its filter through `SearchMessages` with the
plaintext arms only, and then matches the sealed rows of all holds in one
pass:

1. Before anything is stored, `SealedHoldStores` finds the account stores
   of the accounts in the holds' scopes whose content encryption is not
   `off`; with any, the content keys must be open, or the matching fails
   (`hold add` and `retention confirm` open them at their start).
2. Each store is walked by its primary key, 2,000 sealed rows per batch
   (`SealedHoldBatch`). Go opens each row's `sealed_meta` once, never
   `sealed_body` or an attachment text. A sealed attachment text under a
   key that is not open fails the pass.
3. One statement per batch (`MatchSealedHolds`, in a read-only transaction
   with JIT off, since its estimate grows with the holds and a compilation
   per batch cost about 250 ms, and with a plan for each batch's values,
   since the generic plan of the prepared statement walked the whole store
   for every batch) evaluates every hold whose scope holds the store's
   account. It reads the batch's rows with a location of the account once
   for all holds (`r`, materialized), by the batch's key range of the
   primary key. The decrypted subject, From, To and Cc (joined by a
   newline, as the plaintext arm joins them) and attachment names come as
   arrays (`ROWS FROM (unnest …)`), and `from:`, `to:`, `attachment:` and
   `q`'s substring arm run on them with `ILIKE` and the patterns the
   plaintext search builds; `q`'s full text on the row's tokens and on its
   sealed attachment texts with text shown by a location of the account
   (`attachment_text_ok`), each matched by its own content key's query;
   `has:attachment` on its column. The batch's rows, locations and
   attachment texts are read by key ranges. Envelopes are never read.

`q`'s full text is matched in one of two ways:

- **Without a negation** (the usual hold: a word, a name, several words),
  before the walk: one statement per hold and content key for the whole
  pass (`SealedHoldHits`) finds the sealed rows of the hold's stores whose
  tokens match, through `messages_tokens_idx` and
  `attachment_texts_tokens_idx` (an attachment text only with text and a
  location of the store's account that shows it). A query over tokens has
  no weights or phrases, so the bitmap scan needs no recheck and reads no
  row's tokens. Its plan is fixed in its transaction (`LocalTokenLookup`:
  no sequential or plain index scan, `work_mem` 32 MB for an exact bitmap,
  and the key and store conditions as expressions): the planner cannot
  estimate a token's frequency and otherwise walks
  `messages_crypt_key_idx`, reading every row's tokens, about 8 times as
  slow for a word in every message. Go keeps the rows found as a set per
  store and row, a bit per hold, and each batch passes the batch's rows
  of each hold (`hits`), which the statement looks up in a hashed subplan;
  the per-row token arms are evaluated only for the holds that need them
  (`per_row`). Go holds one map entry per sealed row some hold's word is
  in (per 64 holds), estimated at about 100 bytes, and one statement's
  rows while it reads them: about 100 to 200 MB for 1,000,000 rows with a
  word in every message (estimated, not measured).
- **With a negation**, in the batch statement on each row's tokens and
  those of its attachment texts, each matched by its own content key's
  query, only of the rows the cheaper conditions leave: the indexes cannot
  find the rows a word is missing from, and a negated word reads every
  row's tokens, as it reads every plaintext search vector.

A row stored after the lookup and before the walk reaches it is matched
by its full text only at the next matching, as a row stored behind the
walk already is.

A hold over a sealed row thus holds exactly what it holds over its
plaintext, except for phrases: a phrase counts as all its words, and a
negated phrase as true (holdMode). `websearch_to_tsquery` never nests a
negation, so both only widen; `!(a & b)` would narrow. A row that lacks
tokens (`maxTokens`) carries the token of `termsLeftOut`, a word with a NUL
that no text can contain, and every hold with a `q` that has lexemes matches
it: a hold may cover more than its filter says, never less.

**Cost,** measured with `TestContentSearchCost` (`MAIL_ARCHIVE_BENCH=1`)
on PostgreSQL 18.7 in Docker limited to 2 cores and 4 GB, with the
image's default settings (`shared_buffers` 128 MB), on an Apple M4 (10
cores, 16 GB); the Go side ran on the M4's cores. Two accounts of one user
hold 100,000 synthetic messages each (subject, sender, two recipients, a
body of 150 to 450 words with Zipf frequencies over 20,000 words, an
attachment name on a third, an attachment text on every thirtieth), one
sealed, one plaintext. On the target the cores are two to three times
slower: multiply the times by 2 to 3.

| | Plaintext | Sealed |
|---|---|---|
| Search column (`search`, `tokens`) | 453 MB | 433 MB (267 tokens a row) |
| Full-text GIN index | 65 MB, plus 59 MB of trigram indexes | 104 MB |
| Attachment texts' GIN index | 5.8 MB | 6.3 MB |

A page of 50 rows (the median of 15 runs):

| Search | Plaintext | Sealed |
|---|---|---|
| List without a query | 2.0 ms | 1.7 ms |
| A rare word | 13.5 ms | 19.4 ms |
| A word in nearly every message | 59.7 ms | 96.5 ms |
| Two words | 57.2 ms | 93.9 ms |
| A negated word | 314 ms | 527 ms |
| `from:` a word prefix | 20.5 ms | 29.5 ms |
| `to:` a word | 67.5 ms (trigram scan) | 5.1 ms (one token) |
| `attachment:` a word prefix | 45.2 ms | 66.2 ms |

A sealed page costs the decryption of its rows and, with a query, of their
bodies and one `ts_headline` round trip; a negated word reads every
row's tokens, as it reads every plaintext search vector. The index of the
sealed rows is about the size of the plaintext full-text and trigram
indexes together.

**The hold pass** on the 100,000 sealed messages, the sealed pass alone
(`SealedHoldPassForTest`, run again after the matching, so its matches are
stored already), in several hold shapes, one matching for 1, 2 or 10 holds
of different words:

| Holds | `q` and an `attachment:` infix | `q` a rare word | `q` a word in every message | `q` a negated word |
|---|---|---|---|---|
| 1 | 0.69 s | 0.63 s | 1.95 s | 1.84 s |
| 2 | 0.83 s | 0.76 s | 3.05 s | 2.46 s |
| 10 | 1.95 s | 2.34 s | 12.7 s | not measured |
| Per further hold | 0.14 s | 0.19 s | 1.2 s | 0.62 s |

Every shape held the same messages as in the plaintext account. Before the
lookup through the token indexes, a hold with only a word read every row's
tokens once per hold: 2.1 to 3.1 s for one hold and 1.1 to 2.3 s per
further hold (measured in the review of #50). A further hold now costs the
`ILIKE` of `q`'s substring arm on each row's subject and sender, and its
matches: a word in every message stores, and on every later matching
looks up, 100,000 matches a hold, about 1 s per 100,000 matches here. The
whole matching of one such hold, with storing its matches and the
plaintext pass, took 4.7 s for the sealed account and 30.7 s for the
plaintext one (`matchHold` pages through search 500 rows at a time); 10
such holds 43 s and 5 min 5 s.

So per 1,000,000 sealed rows on the target (times 10, then 2 to 3):

- one hold 13 to 21 s, each further hold 3 to 6 s; 10 holds 39 to 70 s;
- a word in every message 39 to 59 s, each further one 24 to 36 s; 10
  such holds 4 to 6.5 minutes;
- adding one hold on a word in every message, which first stores its
  1,000,000 matches (the whole matching, 4.7 s per 100,000 here): 1.5 to
  2.5 minutes, against 10 to 15 minutes over plaintext (3.5 to 5
  minutes since pklnx/archivum#95, below).

These measured figures are the estimate of the hold pass: the maintainer
accepted them in place of the plan's, with no further optimisation and no
background job (pklnx/archivum#50). A hold whose word is in nearly every
message costs its matches on top. 10 such holds over 1,000,000 encrypted
messages can pass the web server's 5-minute limit, as they already do over
1,000,000 plaintext messages (about 50 minutes there by the 100,000-row
figures above; about 17 minutes since pklnx/archivum#95, derived from the
bench below).

**Plaintext matching without snippets (pklnx/archivum#95).** The plaintext
pass reads only each row's hash and sort time, so `matchHold` pages through
`holdPage`: the same filter, with the attachment and envelope matches of
`searchParams`, but with `no_summary` set, which leaves out the snippet
(`ts_headline`), `sealed_body` and `text_match` of the select list, and
with no `AttachmentSnippets`, sealed summaries or `Headlines` in Go. Listings
keep all of them. `TestHoldMatchCost` (`internal/store/hold_match_cost_test.go`)
measured one account hold over 1,000,000 plaintext messages (built with the
mail model above and loaded with `COPY`) on PostgreSQL 18.7 limited to 2
cores and 4 GB, before and after the change, 3 runs each. Before and After
are the medians of the 3 runs. Under search statements, the frequent word
shows medians and the attachment-only word the range over its runs;
storing the matches is the range over all runs of both versions:

| Hold | Held | Before | After | Search statements, before → after | Storing the matches |
|---|---|---|---|---|---|
| A word in 98 % of the bodies | 980,000 | 3 min 35 s | 1 min 43 s | 2 min 57 s → 1 min 8 s | 33 to 47 s either way |
| A word only in 33,334 attachment texts | 33,334 | 2 min 4 s | 2 min 6 s | 55 s to 1 min 11 s → 48 s to 1 min 19 s | 3 to 5 s |

The frequent word gains about half its time. The attachment-only word walks
all rows to check their attachments (more than 5,000 attachment matches),
and runs `AttachmentMatches` again on each of its 67 pages (35 to 57 s a
run); only its attachment snippets, 4 to 5 s a run, are gone, which is
within the spread of its runs (1 min 26 s to 2 min 19 s on a shared host).
The time by statement is the time from the previous statement's end, so it
also holds the Go time between them. Derived from these figures: on the
target (times 2 to 3), one hold on a word in nearly every message over
1,000,000 plaintext messages takes 3.5 to 5 minutes, against 7 to 11
minutes before; 10 such holds still pass the web server's 5-minute limit.
The 7 to 11 minutes measured here replace the 10 to 15 minutes before
pklnx/archivum#95 in the sealed-pass list above, which were extrapolated
from the 100,000-row figures.

### The switch

Part 3a (`internal/store/content_crypt.go`, `internal/archive/content_crypt.go`,
migration `00054_content_crypt`).

- **Switch:** `./archivum account encrypt NAME on|off`
  (`store.SwitchContentEncryption`) in one transaction: on, the content keys'
  table lock first, then a check that encryption at rest is `on`
  (`AtRestNotOnError` otherwise: a keyring that still opens after
  `encryption disable` is not enough) and, if no content key is live, the
  lock on users' own tags and notes, then the account `FOR UPDATE` and, in
  a second statement after the lock wait, whether its store is its own; the
  first content key itself comes last, after every refusal
  ([Tags and notes](#tags-and-notes)); `off` → `enabling`, `on`/`enabling` → `disabling`,
  `disabling` → `enabling`, the other ways `ErrContentUnchanged`. An account
  that is not on its own store gets one first (the store switch of a
  separation, `SwitchSeparate`), so a deduplicating group's other accounts
  keep their plaintext copies. The open run of the account ends as
  `superseded`, a new row in `content_crypt_runs` starts, and the job
  `content_crypt` (key `a<id>`) is queued, with the split when shared rows
  of store 0 exist; a queued job of the account (one that waits) starts
  afresh at once, and a running one runs once more right after its step,
  also when that step reports a wait (#116); the new run drops the old
  cursor. Audited as `account.encryption`. The move of encryption at rest to
  `decrypting` (`SetBlobEncryption`) takes the content keys' lock too and
  refuses while an account is not off or a sealed value exists, so a switch
  on between `encryption disable`'s own check and the move is seen.
- **Lock order:** writers take the account `FOR KEY SHARE`, then the
  locations, then the row; the switch and the end of a run take the account
  `FOR UPDATE`, so no writer is between reading the state and writing its
  form while the state changes. `SettleRow` (separation, split and the
  job's moves) locks the accounts of the row's holders before the row, and
  defers when a holder appears that it did not lock; a move for the job
  (`SettleMode.Encrypt`) only happens while the locked account is
  `enabling`.
- **Job:** while enabling, it first moves the rows of store 0 that only the
  account holds into its store (`SettleMode.Encrypt`; the new branch of
  `messages_storage_guard` lets a row of a retired store move into an
  account store only while that account is `enabling`, no other store has a
  holding of it and no location on it belongs to an account with another
  store; the old file goes to `blob_removals` with the grace period). Then
  it converts in batches (`ContentBatchRows`, `ContentBatchBytes`): per
  batch, the blob lock shared (deletion and purge batches hold it
  exclusively), the account `FOR KEY SHARE` and a check of its state, the
  locations `FOR SHARE`, then the rows `FOR UPDATE`, then their attachment
  texts and the envelopes of their locations; each row with its texts and
  envelopes is sealed (under the current key; a row under an older key is
  sealed again) or opened, in one transaction. The cursor (by hash) is in
  the job's payload with the id of its run, so a crash resumes after the
  last committed batch, a cursor of an earlier run is dropped, and a batch
  over rows already in the target form changes nothing.
- **End:** `FinishContentCrypt` takes the account `FOR UPDATE` and sets
  `on` only when the account is on its own store, no other store holds a
  row of it, and no row, attachment text or envelope of its store is in
  the wrong form or under another key; `off` only when no sealed value is
  left. It ends the run as `done` and writes `account.encryption_done`.
  Otherwise the job records why it waits (`file` for rows a move skipped
  for a missing or damaged file, `separation`, `split`, `deferred`) on the
  run, which `status` shows, and retries after 5 minutes to 1 hour.
- **Form of the texts:** the deferred constraint triggers
  `attachment_texts_form_match` and `messages_texts_form_match` refuse at
  commit an attachment text in another form than its row, whatever wrote
  it (a writer that read the row's form before the conversion locked it
  waits for the row lock instead).
- **Keys of a running process:** `serve` and `worker` started before the
  first content key existed load the content keys again
  (`Store.SetContentKeyLoader`, at most once a second per key id) when a
  write needs the current key or a read meets a key id they do not hold.
- **Legal holds:** the sealed pass reads its stores and looks up the token
  hits after the plaintext pass, so a row sealed between the two is found;
  the accounts with a run that was open during the matching are matched in
  plaintext once more after the sealed pass, for a row opened between the
  two (the start compared with the runs' `finished_at` is the database's
  clock).
- **verify:** `plaintext-content` (a plaintext row, text or envelope in the
  store of an account that is on), `sealed-unreadable` (a sealed value that
  does not open) and `content-key` (a sealed value under a key that is not
  live); all three also for users' own tags and notes, which have to be
  sealed while any content key is live.
- **Logs:** a statement's parameters in PostgreSQL's log would hold the
  content in plaintext; the Compose file sets `log_parameter_max_length=0`
  and `log_parameter_max_length_on_error=0`, and `status` warns while
  content encryption is in use and PostgreSQL logs parameters (also by the
  sample settings `log_min_duration_sample` and
  `log_transaction_sample_rate`); `account encrypt NAME on` prints the same
  warning.
- **Rollback:** `00054` down refuses while a run is open and restores the
  guard of `00047`. A run of an account that is deleted or purged ends with
  it.

### Rights, group settings and rotation

Part 3b (`internal/store/content_rights.go`, `internal/web/encryption.go`,
migration `00055_content_encryption_rights`).

- **Rights** (`store.SwitchContentEncryptionAs` with
  `ContentSwitchOptions`): the web API switches as a user. After the
  account's `FOR UPDATE` it reads the owner in its own statement and refuses
  anyone but the owner (`ErrContentOwnerOnly`; admins pass no owner and are
  not checked). Switching on with `NoSeparation` (an owner who is not an
  admin) is refused when the account is not on its own store
  (`ErrContentNeedsAdmin`): a separation is an admin's decision. Switching
  off (from `on` or `enabling`) reads the lock under the account's lock,
  then the owner's `users` row `FOR SHARE` and the group `FOR SHARE` (the
  order of `account_store_for`), and refuses with `ContentLockedError`. The
  web handler checks owner, lock (without locks, `ContentSwitchLock`) and
  then the step-up, so a refused caller spends no login attempt; the store
  checks again under its locks. `./archivum account encrypt off` is refused by the
  lock too.
- **Group settings:** `customer_groups.encryption_default`,
  `encryption_locked` and `no_offline_copies` (read by
  [`OfflineScope`](#offline-copies-the-change-log)). `SetGroupEncryption` locks the group `FOR UPDATE`
  (a switch off waiting on its `FOR SHARE` then reads the new lock); the
  default on takes the content keys' lock first, needs encryption at rest on
  and creates the first content key. `accounts_store_insert` reads the
  default at insert: for an account with an owner and the state `off`, it
  locks the owner's `users` row `FOR SHARE`, enters the group
  (`customer_group_entry`, whose update at the group's first account is
  the strongest lock the insert takes on the group, first, so no lock is
  upgraded later) and reads the default `FOR SHARE`; with it on, the account starts
  `on` on a store of its own (`account_store_for` with `encrypted`), with
  no run and nothing to convert. A default set or cleared concurrently
  either commits before the insert reads it or waits for it.
- **Rotation:** `RekeyContentKeys` (under the content keys' lock, in the
  rekey's last transaction): when keys are live and the newest is not under
  the new data key, a new content key and, per account `FOR UPDATE` in id
  order, a run with direction `reseal` for an account that is `on` (an open
  run of another direction left over from a crash ends as `superseded`; an
  `enabling` one keeps its run, whose end already wants every row under the
  current key) and its job made due. The job seals the rows of a reseal
  under the current key and ends the run like a switch on
  (`FinishContentCrypt`, `account.encryption_done` with `reseal: true`).
  After every run, and in the rekey, `RetireOldContentKeys` retires every
  live key but the newest that no row, attachment text or envelope names.
- **Content form lock** (advisory lock class `0x6d6a`, key 0): a legal
  hold's matching holds it shared (`pg_advisory_lock_shared`) from before
  the plaintext pass to after the re-match of changed accounts, on a
  connection of its own outside the pool, as the migration lock; a
  conversion batch takes it exclusively inside its transaction with a
  try-lock, after the blob lock and before any row lock. When it is busy
  the batch rolls back, waits for the lock in a transaction of its own that
  holds nothing else, and retries, so a conversion never waits for a
  matching while it holds rows, and a row cannot change form twice during
  one matching (sealed, opened, sealed again) and escape both passes. The
  matching ends its hold with an explicit unlock on the lock connection
  right after the last pass and before it records the holds as matched; if
  that unlock fails or finds no lock (the connection died), the matching
  fails without recording them (#116). `matchChangedForm` and the sealed
  pass's lookup after the plaintext matching stay as second defences (tested
  with the lock bypassed).
  - **Connections:** a matching uses its lock connection outside the pool
    and one pool connection at a time for its queries. At most one
    conversion batch per `Store` waits for the lock in PostgreSQL, with a
    pool connection (`formWaitSlot`, as `blobWaitSlot` for the blob lock);
    the others wait in Go without one, and the slot is given back as soon
    as the lock is granted or the wait fails. So waiting batches pin at
    most one pool connection: a matching gets a connection as long as the
    pool has one more than that batch and the connections other locks pin
    (a sync lock, a deletion or purge session); a pool of 2 suffices for a
    matching and waiting conversions alone
    (`TestHoldMatchingWithWaitingConversionsOnSmallPool`). A pool of 1 is
    not enough for a matching while a conversion waits (both wait for the
    one connection); `Open` does not refuse it, because `migrate` and other
    commands are tested on one connection (#116).
  - **Serialization:** conversions take the lock exclusively, so batches of
    different accounts run one after the other, also with several job
    workers after a `rekey`; each batch is short (`ContentBatchRows`,
    `ContentBatchBytes`). While a batch waits, PostgreSQL queues later
    shared requests behind it, so a web `hold add` (`MatchLegalHold`) that
    starts while a CLI or deletion matching runs and a conversion waits
    waits for that matching to end. A conversion starves only while
    matchings overlap without a gap.
- **Rollback:** `00055` down refuses while a reseal run is open, restores
  `accounts_store_insert` of 00053 and drops the group columns; ended
  reseal runs stay, under the CHECK of 00054 restored `NOT VALID`.

### Web UI and demo

Part 3c (`web/src/AccountEncryption.tsx`, `encryptionText.ts`,
`encryptedScope.ts`; `UsersPage.tsx`; `tools/demo`).

- **Accounts pages.** `GET /api/accounts` carries each own account's
  `encryption`, `encryptionProgress`, `encryptionLocked` and `ownStore`, and
  each shared account's `encryption` (`ListFolderCounts` reads
  `content_encryption`; an auditor's projection carries it too). The table
  and the account's page show a tag while it is not `off`; the page's
  **Encryption** section shows the state, a progress bar of the open run
  (rows converted of rows to convert) and its waiting reason. `useAccounts`
  polls every 2 seconds while a run is open and does not wait (or a sync or
  a complete deletion runs), otherwise every 30 seconds: a run that waits
  can wait for days. The page lists the user's own accounts, so the user is
  the owner there (the user's page of the Users page lists another user's
  accounts for an admin, `GET /api/users/{name}/accounts`, with **Switch
  on…** only: `SwitchOnModal` with `owner`, sent as `?owner=`): **Switch on…** shows unless the account is on a group
  store and the user is not an admin (`ownStore`; the server refuses with
  `encryption_needs_admin` anyway),
  **Switch off…** opens a `DangerModal` with the step-up of auditor grants
  (password, and a code with 2FA) and the typed name, whose primary button
  stays disabled until the name matches exactly; with `encryptionLocked`
  it is disabled. Refusals map to texts by code (`encryption_locked`,
  `encryption_needs_admin`, `encryption_owner_only`,
  `encryption_at_rest_off`, `401`, `Retry-After`).
- **Groups table.** Two columns and a dialog per group (`GroupAsking`
  kind `encryption`) with two checkboxes; Save sends one `PATCH` per changed
  setting, under the API's rule of one field per request. With one group
  (no groups are shown, #470), an **Encryption** section under the users
  table shows the two settings as tiles and opens the same dialog
  (`single`: heading and lock help without the group).
- **Search notice.** The mail list shows a note while the filter has a text
  part (`q`, `from`, `to`, `attachment`) and the scope (`account=`, or all
  own and shared accounts) holds an account whose `encryption` is not
  `off`.
- **Demo.** `tools/demo` turns encryption at rest on for its new instance
  (`EnableAtSetup`, with an archive key made up per run) and opens it as
  `serve` does (`OpenAtRest`, writer, content keys); the account `private`
  is switched on and its job run until `on`, and a background pool runs the
  `StoreSplitter` kinds for switches made in the UI.
  `web/e2e/encryption.spec.ts` searches it.

## Journaling and fills

An smtp account has one folder, `store.SMTPFolder` (`JOURNAL`).
`Store.ReceiveMessage` stores what arrives over SMTP there, with an
envelope; a fill (`archive.Filler`) imports from IMAP into the same folder,
without one. The envelope is what tells them apart: `filled` in the message
view, `FindReceivedLocation`, `FirstReceived` and `JournaledMatchCandidates` only
count locations with an envelope.

Both write into one folder at the same time (deliveries take no sync lock),
so they number their locations the same way:

- A delivery takes the folder row with `LockFolder` (`SELECT … FOR UPDATE`),
  checks for an existing location with an envelope and takes the next UID
  with `NextUID`, which also sets `folders.last_synced_at`: `LastReceived`
  reads it as the last delivery.
- A fill's batch (`Store.SaveFillBatch`) takes the same row lock, checks inside
  the transaction which messages the folder already holds (`LocationsInFolder`,
  once for the batch; they count as `present`), inserts the rest and reserves
  their UIDs at once with `AllocateUIDs`. That leaves `last_synced_at` alone,
  and the locations are inserted without `ON CONFLICT`, so a clash would fail
  rather than merge into another location. The fill's own check before
  downloading the bodies only saves work.

The lock order is the same in both: attestation fence, folder row, message
rows. Batches insert their messages in the order of the hashes
(`sortBatch`, also in `SaveBatch`), so two batches cannot deadlock on
message rows. A fill holds the account's sync lock for writing for its whole
run, like a sync, which keeps removal, other fills and `verify`'s orphan
check out.

Fills from before `JOURNAL` (migration 00027) have a `folder_prefix` and
write into `PREFIX/<IMAP folder>`, with the same code path.

### Envelope address keys

Every envelope carries `addr_keys` (migration 00058, pklnx/archivum#128,
part 1): a list of keys from which a later step finds the envelopes that
name an address, through the partial GIN index `envelopes_addr_keys_idx`.
Word tokens (`rcpt_tokens`) cannot match a whole address, MAIL FROM has no
token, and the plaintext arrays keep the original case.

- **Keys** (`store.EnvelopeAddressKeys`): each non-empty address of MAIL
  FROM and of every recipient, trimmed and lower-cased in ASCII (`A`–`Z`
  only, so that Go and PostgreSQL agree), without duplicates, sorted. The
  `+` part stays: `anna+news@example.com` is another address. An envelope
  without addresses has `{}`.
- **Form.** A plaintext envelope holds the keys themselves; they add
  nothing a reader of the database does not see in `mail_from` and
  `rcpt_to`. A sealed envelope holds the [address tag](#tokens-and-tags)
  of each key under the content key it is sealed with, sorted. Two NOT
  VALID checks hold for every row written since 00058:
  `envelopes_addr_keys_set` (keys present, no NULL entry) and
  `envelopes_addr_keys_form` (a sealed envelope's keys are 32 hex digits
  each). Rows from before are not checked; a later release may `VALIDATE`
  both once the backfill is done. `envelopes_addr_keys_set` validates only
  after the envelopes the backfill skipped (below) have keys or are gone,
  so that release has to resolve them first.
- **Writers.** `InsertEnvelope` and `InsertSealedEnvelope` (`writeEnvelope`,
  a delivery or an Exchange report), `SetEnvelopeRecipients`,
  `SetPlainEnvelope` and `SetSealedEnvelope` (`mergeRecipients`, and the
  content conversion in both directions), and the backfill's
  `SetEnvelopeAddressKeys`. `TestEnvelopeWritersSetAddressKeys` fails when
  a statement that writes envelopes leaves `addr_keys` out; the checks
  catch a writer at run time. `encryption rekey` rewraps the content keys
  only and writes no envelope, so the tags stay valid.
- **Repeated delivery.** `mergeRecipients` keeps the envelope's first MAIL
  FROM and its first `received_at`: recipients a later delivery of
  identical bytes adds (a split Postfix transaction, a second Exchange
  report) join the same envelope with the first delivery's time, and a
  later delivery's other MAIL FROM is not kept, so it is never keyed.
- **Backfill** (job `envelope_address_keys`, key `all`, queued by 00058
  when envelopes exist; `internal/jobs/address_keys.go`, registered in
  `jobRegistry`). Its first run counts the envelopes without keys once; its
  payload is the cursor `{"after": <location_id>, "left": <estimate>,
  "skipped": <n>}`. Each run takes up to 500 envelopes
  (`EnvelopesWithoutAddressKeys`, after the cursor, in location order) and
  handles them in one transaction (`Store.FillEnvelopeAddressKeys`, in
  `inWriteTx` with the blob lock): the blob lock shared and the attestation
  fence, as the writers and the content conversion take them, then the
  accounts of their account stores `FOR KEY SHARE` once
  (`LockStoreAccounts`, id order; a group store has none), then each
  location and its message row `FOR SHARE` (`LockLocationForAddressKeys`,
  in location order), then the envelope `FOR UPDATE`; a sealed envelope is
  opened with the content keys. On an account store this is the order of
  the writers and of a purge (the account first, then its rows). A
  retention deletion batch and a purge batch delete their locations in no
  order of the batch's, but hold the blob lock exclusively while each of
  their batches runs (`TryLockBlobs`), so a backfill batch waits for them
  before it locks a row, and they wait for a running batch; this holds for the purge of an
  account whose locations are on a group store, for which the batch locks
  no account, and for a purge resumed by the web server's retention check
  (`resumePurge`, `internal/archive/retention.go`), which runs beside the
  job pool. One locker still takes a batch's rows in another order: a
  content conversion (all its locations `FOR SHARE` by id, then its message
  rows `FOR UPDATE` by hash), which holds the blob lock shared like the
  batch. When it crosses a batch on two rows, PostgreSQL ends one side with
  a deadlock error (40P01): that job run (the backfill's or the
  conversion's) fails and is retried from its cursor. Nothing is lost and
  nothing waits forever. It needs two job runners at once (a second worker,
  serve and worker both running jobs, or one process with
  `ARCHIVUM_JOB_WORKERS` above 1), so it is rare, and the batch keeps its
  simple order (`TestEnvelopeAddressKeysDeletionBatch` covers the deletion
  batch). The keys are written in the envelope's form with
  `WHERE addr_keys IS NULL`, so a writer that got there first wins. A
  location that moved to another store since it was read ends the batch;
  the next one reads it again. `left` is lowered by what each batch passed,
  so it is an estimate (envelopes deleted meanwhile keep it high). A sealed
  envelope that does not open while the content keys are open (damaged, or
  under a key that is not live) is skipped, logged by its location and
  counted in `skipped`; verify reports it. Without open content keys the
  batch fails with `content keys are not open` and writes nothing, and the
  job retries from the same cursor (100 attempts, backoff up to an hour);
  serve and worker queue a failed one again at start (`addressKeysAtStart`,
  `RetryFailedJobs`, which keeps the payload). `./archivum status` prints
  `address keys: N envelopes left` from the payload while the job is not
  done, and the skipped count while its row is kept (until a day after the
  job ends; the count goes with the pruned row, and verify still reports
  the envelopes). `GET /api/accounts` gives the same estimate as
  `addressKeysLeft`. Neither promises that every envelope has keys when it
  reaches 0: a skipped envelope never gets them, so its message matches no
  address. Until an envelope has
  keys it matches no address (`key = ANY (NULL)` is NULL): the later
  access step fails closed.

### Recurring fills

A recurring fill reuses the statuses of a fill. One fill per account is in
progress at a time (`smtp_fills_running_idx`); the account's sync lock
guarantees the same.

| Column | Meaning |
|---|---|
| `recurring_since` | Set when the fill became recurring (created so, or switched on); never cleared. The fill then uses the two-hour rule instead of the cut-off, and a resume makes it recurring again. |
| `keep_running` | Recurring and not stopped. Stopping clears it and the password. |
| `interval_seconds` | `NULL` for `ARCHIVUM_SYNC_INTERVAL`; otherwise whole minutes from 5m to 720h. The floor `ARCHIVUM_SYNC_INTERVAL_MIN` applies when reading. |
| `run_started_at` | Start of the current or last run, by the runner's clock. The next run is due an interval later (`Schedule.NextFill`). |
| `status` | `running` during a run, or while a new or resumed fill waits for its first; afterwards the run's outcome `ok`, `partial` or `failed`, with `finished_at` and `error`. A stopped fill is `cancelled`. |

Between runs an active recurring fill keeps its sealed password; the CHECK
`smtp_fills_password_check` allows a password only while a fill runs or
keeps running. `FinishFill` records the run in `smtp_fill_health` in the
same transaction (`ok` and `partial` end the streak, `failed` extends it).
`StartFillRun` sets the next run going and resets the folders' `done`,
error and counts, so the counts are those of one run.

**Scheduling.** `archive.FillRunner` (one queue, one fill at a time, apart
from the sync `Runner`) queues running fills every minute, as before, and
the recurring fills whose next run is due (`RecurringFills`: active, between
runs, account enabled and not removed). It uses the sync runner's
`Schedule`; `ARCHIVUM_SYNC_INTERVAL=0` turns the scheduled runs off (a
run in status `running` is still finished). For
`RecurringStartHold` (70 minutes) after the web server started
(`HoldUntil`) it starts no run of a recurring fill: after an outage the mail
server retries the journal copies it queued (Postfix every 4000 seconds at
most), and the fill must not import the mailbox copies first. A long
one-time fill delays the recurring runs behind it; they show as queued.
After each run, `AfterRun` wakes the notifier.

**A run.** `Filler.Run` takes the account's sync lock, as for any fill, and
calls `StartFillRun`. A recurring fill whose account is disabled or removed
is skipped without a change (`ErrFillSkipped`, also in `RunLocked` for a run
already started), so it neither fails nor changes its health. One `now` per run decides by INTERNALDATE: journaled
(a message with an envelope in the account and the same `journalKey`, see
below) first, then younger than
`RecurringGrace` (two hours) waits, anything else is imported, also without a
Message-ID; a date more than a day in the future counts as old. The headers
are sorted by UID, and a folder's `last_uid` moves only over decided UIDs up
to the first one that waits, or whose body was requested but did not come
back (`watermark`); later UIDs are decided again by the next run. Before fetching bodies, a recurring fill leaves out what it
imported before: `FillImported` matches Message-ID, INTERNALDATE and
`RFC822.SIZE` against this fill's locations, which makes moved messages,
renamed folders and rescans after a `UIDVALIDITY` change cheap. Identical
bytes without a Message-ID are caught by `LocationInFolder`, before the
fetch, and by `LocationsInFolder` under the folder lock. Moves and deletions in the mailbox
are not reconciled.

**The journaled check** (fills and `import --journal`). `journalKey` (`internal/archive/journalkey.go`) is the
only comparison: the Message-ID, the Date as Unix seconds, and a SHA-256
over the From addresses (lowercased, without display names; the `<…>` parts
when the decoded value no longer parses) and the Subject in NFC, all taken
from what `ParseHeaders` returns. The mailbox side parses the four fields
`ListHeaders` fetches (`BODY.PEEK[HEADER.FIELDS (MESSAGE-ID DATE FROM
SUBJECT)]`; a fill keeps only the key per listed message, `fillHeader`) or
the file's header. The journaled side uses the stored columns `message_id`,
`sent_at`, `from_addr` and `subject`, which `BuildMeta` filled from
`ParseHeaders` (NULL is empty), so no file is read and no migration was
needed. `JournaledMatchCandidates` pre-selects rows with an envelope in the
account by Message-ID (`messages_message_id_idx`) and
`date_trunc('second', sent_at)`, at most ten per message of the batch; a cut
can only cause duplicates. A message without a Message-ID, a Date that
parses or a From never counts as journaled. `import --journal` schedules a
file for removal only for a message the check matched.

New IMAP folders are picked up through the fill's folder filters. A folder
the server marks `\Trash` or `\Junk` is filled only if it already has a
`smtp_fill_folders` row (created from the folders the user confirmed when
the fill started or was switched on) or `included_folders` names it;
otherwise the run skips it and records it in `unconfirmed_folders`.

**Switching on an earlier fill.** `SetFillRecurring` gives an ended fill the
new password and starts its first run. The first time a fill becomes
recurring, its folders get `last_uid = 0`, so the run applies the new rule
to what the cut-off left out. If the fill is from before `JOURNAL`,
that run first calls `ConvertLegacyFill`: in batches of 5,000, under the
`JOURNAL` row lock, it copies one location per message from the fill's own
folders (`DISTINCT ON (message_sha256)`, none for a message `JOURNAL` holds)
with `JOURNAL`'s `UIDVALIDITY` and UIDs from `AllocateUIDs` (refused past
`2^32-1`), and retries a batch that fails with `23503` (a message retention
deleted meanwhile). Then its IMAP folders point at `JOURNAL` with
`last_uid = 0`, so the scan applies the new rule to what the cut-off left
out. No files are written, and the old folders keep their locations.

**Stopping and restarts.** `CancelFill` stops a running or recurring fill
and wipes the password; a running batch notices at its `FillStatus` check.
A run interrupted by a shutdown stays `running` with its password and
continues at the next start. Removing an account stops its recurring fills
too (`CancelAccountFills`).

**Health.** `smtp_fill_health` has the columns of `account_sync_health`.
`FillHealth.State` and `SyncHealth.State` share `HealthState`; the stale
time counts from the last success, or from `recurring_since`; a fill counts
as busy while it waits behind its account's lock, and since the server's
start during the hold after it. `/healthz/sync`
puts the smtp account's ID into `failing` or `stale`, and
`CountFailingByOwner` counts it for admins. `Notifier.Deliver` has a pass
for fills (`ClaimFillNotifications`), between the sync pass and the loss
alerts; its event IDs are `fill-<id>-<since>-<event>`.

## Attestations

An attestation (`archive.Attest`) covers the `messages` rows with
`after < seq <= upto`, where `after` is the previous attestation's `upto`,
and the `message_deletions` rows in the same way. `messages.seq` is an
identity column with `CACHE 1`. A sequence value is drawn at `INSERT` and
becomes visible at commit, so `max(seq)` alone is not a safe upper bound:
a transaction holding seq 100 may commit after one with 105 is visible.

The **attestation fence** (advisory lock class `0x6d64`, key 0) orders the
two. Every transaction that inserts into `messages` or `message_deletions`
runs through `Store.inWriteTx`, which takes the fence shared as a
transaction lock, after the blob lock where the transaction takes that
itself (`ReceiveMessage`) and before any row lock. The attestation takes
the fence exclusively as a session lock on its own connection, which waits
for every writer that already drew a value and makes new ones queue. It
then starts a repeatable read transaction, whose first query (the bounds)
takes the snapshot, and releases the fence at once. All rows with
`seq <= upto` are in that snapshot, and none can appear later. Writers wait
only that long; `lock_timeout` (30 s) bounds the wait for running batches.
A test in `internal/store` parses the package and fails if an insert into
either table runs outside a function passed to `inWriteTx`, or if the locks
are taken in another order.

A second advisory lock (`0x6d65`) lets one attestation be written at a
time. The leaves are streamed in seq order into a temp file in
`attest/leaves/` and hashed; the row is inserted in the snapshot's
transaction; after the commit the leaves file is renamed into place and the
line appended to `attest/attestations.jsonl` with `fsync`. Before writing,
`catchUp` checks the database chain and compares the file with it: entries
only in the database (a crash after the commit) are appended, with their
leaves rebuilt from the database (`ListAttestedRange`); any other
difference stops the run.

**Formats and key sets** (#36). A key set is an Ed25519 key and, for a
hybrid set, its ML-DSA-65 partner (`attest.KeySet`); key files list them as
SPKI PEM blocks, each ML-DSA-65 block right after its Ed25519 block, and
`attest.Keys` maps each trusted Ed25519 key to its partner (`""` for none).
An Ed25519-only signer writes format 1 (`mail-archive attestation v1`),
byte for byte as before; a hybrid one writes format 2: the text starts
`mail-archive attestation v2` and `alg ed25519+ml-dsa-65` and ends with
`pq-key`, Ed25519 signs it as in format 1 and ML-DSA-65 signs it with the
context `keepia-archive attestation v2` (hedged, so `Entry.Same` compares
both signatures). The file line starts with `"format":2`, so an older
version stops at that member. `Keys.Trust` refuses an Ed25519-only text
under an Ed25519 key that has a partner, and a format 2 text that names
another ML-DSA-65 key. `attest.ChainChecker` checks a chain one entry at a
time: links, ranges, no format 1 after format 2, and, without a trusted key
(nil), the pairing the chain itself shows. The columns `format`, `alg`,
`pq_public_key` and `pq_signature` (migration 00046) hold format 2 in the
database; `status` reads the newest row through a query of older columns
only, so it works while 00046 is pending.

## GoBD export format v1

The GoBD export (#394) hands one customer group's mail to a tax audit
("Datenüberlassung", GoBD Rz. 167). `internal/gobd` writes and verifies the
format; `archive.GoBDExport` selects from the archive (part 2, #444). An export is a
directory, or the same tree as a ZIP. Paths are ASCII and never derived from
folder or group names:

```
README.txt                 German, then English (CRLF): contents, customer group, columns, how to verify, limits
index.xml                  description standard of the GoBD annex (UTF-8 declared): tables messages, locations, missing
messages.csv               one row per exported message (primary key sha256)
locations.csv              one row per selected place of a message (foreign key sha256 to messages)
missing.csv                messages of the selection without a valid file (sha256;file;reason), at most 100,000
mail/YYYY/MM/<sha256>.eml  original bytes; YYYY/MM is the month of sort_at in the export time zone
attest/attestations.jsonl  the attestation the statement names; the whole chain with "chain full"
attest/signing.pub, attest/retired-keys.pem
attest/leaves/<seq>.txt    only with "leaves yes"
SHA256SUMS                 GNU coreutils format ("<sha256>  <path>") for every file above
STATEMENT.txt              the signed export statement
```

**Pass order.** The writer (`gobd.Writer`) takes the files in one order, the
same for both sinks, so a ZIP needs no spool: the message files (`AddFile`,
which checks each file's bytes against its SHA-256 and size while copying),
then `messages.csv` (`AddMessageRow`, in the same order), `locations.csv`,
and in `Finish` `missing.csv`, `attest/`, README.txt, index.xml, SHA256SUMS
and STATEMENT.txt. It keeps no list per message: `Finish` gets the message
paths again from the caller (`Final.Files`) and compares them with a running
digest of `AddFile`, and the rows of `messages.csv` are checked against the
files the same way. Missing messages appear only in `missing.csv`, never in
the other tables. A ZIP entry cannot be taken back, so a message file that
fails its check while being copied into a ZIP breaks the export
(`ErrCannotUndo`); a directory sink removes it.

**From the archive** (`internal/archive/gobd.go`, `internal/store/gobd.go`).
One export runs on one dedicated connection. First, outside any
transaction, it waits for an attestation being written (a blocking
`pg_advisory_lock` on the writer lock, bounded by the command's context)
or, with a key and new messages, writes one; then it opens one read-only
`REPEATABLE READ` transaction, so the snapshot holds the attestation the
statement names. In it, the selection is resolved (hold, grant, the users
of a whole group), its customer group checked (on resume first against the
state file, then that it is one group, then against `--group` /
`--without-group`: `ErrGroupChanged`, `ErrSelectionSpansGroups`,
`ErrGroupClaimMismatch`), and built as a `store.Scope`: `OwnerScope` per
owner, `RestrictScope` for named accounts and folders and for a grant,
`MergeScopes`, then the period (an account without an owner is narrowed
to its named folders the same way), so the export shares the read predicate
(`scope_folder_granted`) with every other read; an export by hold adds
`location_holds`. The command line runs the same resolution in a short
snapshot of its own before the audit entry. The passes are B (emls, keyset
over `messages.seq`, 1000 rows a page, each file opened once by its hash
with `OpenMessage`, plaintext or encrypted at rest, never by the stored
path; a missing, unreadable or wrongly sized file (the plaintext size)
goes to the missing list before anything is written), A1 (`messages.csv`, the same keyset), A2 (`locations.csv`,
keyset over `message_locations.id`) and C. After the transaction, one read
committed query compares the selected users' and accounts' groups with the
snapshot (`GoBDResult.Moved`, exit 3). No row or advisory lock is held
while the export runs.

**Sinks.** `gobd.DirSink` writes into `<out>.partial`: directories 0700,
files 0600, each file under a temporary name (`.tmp-…`) renamed on commit.
Before SHA256SUMS the writer syncs everything (`syncfs` on Linux; where it
is not available, every file and directory one by one), and `Close`
removes the resume state, syncs again, renames the directory to `<out>`
and syncs its parent. A resumed export (`ResumeDirSink`) reads
`.export-state.json` (id, selection, time zone, the location cutoff
`max_location_id`, the group, the chain and leaves options), removes
everything but the emls, removes the emls that are no longer selected or
not at their path, keeps those whose size and SHA-256 are right
(`Writer.KeepFile`, without reading the archive's copy) and writes the
rest. A ZIP is written to `<out>.partial`, synced and renamed; it is never
resumed and removed on failure. The ZIP limit (200,000 messages) and a
free-space estimate are checked in the snapshot before the first file.

**CSV.** UTF-8 without BOM, CRLF, `;`, every text value in `"`, integers and
the `date` column (`DD.MM.YYYY`) without quotes, a header row. Inside a value,
`"` becomes `'` (GoBD annex, item 4), CR, LF, TAB, other control characters
and U+2028/U+2029 become a space, so each record is one line; a value longer
than 32,768 bytes is cut at a character boundary; a value starting with
`= + - @` gets a leading `'` (`internal/csvsafe`). The `.eml` stays
authoritative. The primary key columns lead (the description standard's DTD
lists `VariablePrimaryKey` before `VariableColumn`): `sha256` in messages and
missing, `sha256` to `uid` in locations. index.xml follows the structure of the
2004 DTD; it was not validated against the DTD from CaseWare, which is
available only on request.

**Statement** (`attest.Statement`). One field per line, starting with
`mail-archive export v1`: `id`, `created` (UTC), `software`, `selection`
(compact JSON), `time-zone`, `group-id N` and `group "<name>"` (JSON-quoted,
so any name stays on one line) or `group none`, `owners [...]` (sorted JSON
array of user names), `messages`, `locations`, `missing`, `bytes`,
`complete yes|no`, `resumed yes|no`, `chain one|full`, `leaves yes|no`,
`sha256sums <hex>`, `attestation <seq> <hash>` or `attestation none`,
`key <base64>` or `key none`, and last `sig <base64>` or `sig none`. The
Ed25519 signature, made with the attestation key, covers every line before
`sig`. With a hybrid key set the statement is format 2: it starts with
`mail-archive export v2` and `alg ed25519+ml-dsa-65`, has `pq-key <base64>`
(the ML-DSA-65 public key) after `key`, and ends with `sig` and
`pq-sig <base64>`; both signatures cover every line before `sig`, the
ML-DSA-65 one with the context `keepia-archive export statement v2`. A
format 2 statement is always signed. The first lines differ from an
attestation's (`mail-archive attestation v1`, `v2`) and from each other, so
no signature passes for another kind or version; a header with another
version number is refused with "not supported by this version of archivum;
update it".
`ParseStatement` accepts only the canonical form (the fields written again
give the same bytes), so what it returns is what the signatures bind.
`Statement.Verify` applies the key-set rule of the attestations
(`Keys.Trust`): a format 1 statement under the Ed25519 key of a hybrid set
is refused, a format 2 one must name that set's ML-DSA-65 key. `export
verify` also reports a signed format 1 statement that names a format 2
attestation.

**Chain readers.** No command holds the attestation chain: the database is
read in pages of 256 rows (`Store.EachAttestation`, the export's
`GoBDSnapshot.EachAttestation` in its snapshot), the file a line at a time
(`attest.FileReader`). The export writer gets the chain as a function
(`Final.Chain`) and checks start, gaps, count and last entry while it
writes. Catch-up and `attest check` read in passes: the first checks, the
later ones stop at the first pass's newest seq; catch-up writes only tail
entries whose `Entry.Digest` is the one the first pass checked. `export
verify` keeps a span per entry (seq, range, leaves digest, `Entry.Digest`),
about 100 bytes.

**Verify** (`gobd.Verify`, `archivum export verify`). Offline, without a
database, configuration or key. In order: the entries (names, duplicates also
after lowercasing and NFC, `..`, absolute paths, backslashes, directory,
symlink, encrypted or oddly compressed entries), the statement and its
signature (keys from `--public-key`, which must be the customer's copy kept
off the archive's host, not the one shipped in the export; else the export's
`attest/`, which shows only consistency), SHA256SUMS against the statement and the entries, the three
tables line by line against their format, each other and the statement's
counts, every message file against its name and size, index.xml against the
tables, the attestation against the statement and `--attestations` (one entry:
in the copy; a full chain: a prefix of it), each message against the leaves
file of its attestation (from the export or next to the copy), the
`locations.csv` owners against `owners`, and `--expect-group`. Directories
are read through `os.Root`, so a symbolic link cannot lead outside.

Memory on 4 GB / 2 cores: the directory writer stays at a few MB whatever
the number of messages (one table line, the missing list, the digests of the
few fixed files). archive/zip keeps about 290 bytes per entry until the end,
which is why a ZIP holds at most 200,000 messages (`MaxZIPMessages`): measured
at 200,000 small messages, 56 MB of live heap before the central directory is
written, about 190 MB resident with Go's default GC target. Verify keeps
about 90 bytes per message file and one line of a table at a time (at most
1 MiB): a 200,000-message ZIP took 3 s and about 200 MB resident, a
50,000-message directory 1 s and 52 MB. Before archive/zip reads a ZIP, a
prescan walks the central directory in constant memory. Because archive/zip
reads only the central directory while streaming unpackers read the local
headers, the prescan also requires the local entries to follow each other in
the records' order from offset 0 up to the central directory without a gap,
each with the record's name, flags, method, time and extra field and, in its
data descriptor, CRC-32 and sizes (two small reads per entry and no memory per
entry: 0.22 s and 7 KB allocated for 200,000 entries). The rule behind both
checks is that **every byte of the file is accounted for exactly once**: by a
local header, a data descriptor, a central directory record, the end records,
or compressed data that the decompressor consumes in full; and every field is
fixed or checked against another one, except that the version needed (up to
4.5) and the mode bits (within 0644) are only bounded. Unpackers differ in
which records and fields they follow, so one that is not checked could show
them something other than the signed export. The end records are the last bytes
of the file and agree field by field, and the directory ends where they start
and has exactly the records they name. A zip64 locator is checked even when the
end record does not need it, because some unpackers follow it anyway. The only
extra fields are the time stamp and, for a value that does not fit in 32 bits,
the zip64 field; an entry's attributes are those of a plain file without
execute, special or foreign write bits. Both zip64 layouts of archive/zip's
writer are accepted: up to Go 1.26 it marks both sizes of an entry and all
three fields of the end record as soon as one value does not fit, from Go 1.27
only the values that do not fit; exports of earlier releases can have either. A
new Go version that changes the layout fails `TestZIPWriterLayouts`. The
prescan accounts for the records and each entry's extent; verify reads every
entry it checks through one path, `openZIPEntry`, which takes the raw bytes
(`zip.File.OpenRaw`), inflates them
through a byte-counting `io.ByteReader` (so flate never reads ahead), and at
the end of the stream requires that the consumed bytes equal the compressed
size, and checks the CRC-32 and the uncompressed size itself. Data after the
end of a Deflate stream, which archive/zip's own reader never looks at, is
refused that way. Only what archive/zip's writer produces is accepted:
Deflate entries, and zeros in the local header's CRC and size fields when a
data descriptor follows. The decompressors and buffers are pooled, so this
costs nothing measurable over archive/zip's reader (200,000 entries: 2.75 s,
767 MB allocated in all, against 2.9 s and 781 MB before). It refuses
more than
300,000 entries, more than 1 KiB of name, extra field and comment per entry or
64 MiB in all, and data before the archive (which would make archive/zip read
other records than the prescan); a declared size that Deflate cannot reach
from the compressed size is refused too. A crafted ZIP therefore costs verify
at most about 150 MB of live heap, and reading time in proportion to its
size. Both are single-threaded (one core); SHA-256 and Deflate set the speed.

## Reconcile

After a folder synced without error, `Syncer.SyncAccountWith` reconciles it
when it is due (`folders.last_reconciled_at` older than the interval, with
10 % slack, or a forced run). It uses the same connection, still in the
folder's `EXAMINE`, and the same account lock as the sync.

1. `imapsync.ListFlags` sends `UID FETCH 1:* (UID FLAGS)` (never for an
   empty folder) and fails with `ErrIncomplete` if fewer messages came back
   than the folder holds after the command (`EXISTS`, kept current by the
   client). Folders above `MaxReconcileMessages` (2,000,000 by default,
   `ARCHIVUM_RECONCILE_MAX_MESSAGES`) are refused. The two slices are
   allocated once for EXISTS + 1,000 messages, at most the limit, which is
   all `ListFlags` accepts; distinct flag combinations may take 4 MiB,
   each charged its bytes plus 88 B for its map entry (`flagSetOverhead`).
2. The UIDs go into a `[]int64`; each message's flags without `\Recent`,
   sorted and joined by spaces, into a `[]string`, with one string per flag
   combination through a map.
3. `Store.ReconcileFolder` locks the folder row, checks its `UIDVALIDITY`
   and runs one statement (`ReconcileFolder` in `queries/reconcile.sql`):
   the arrays are unnested into a materialized CTE and joined with the
   folder's current locations up to `last_uid`. Data-modifying CTEs then
   mark missing locations gone, clear `gone_at` on listed ones, write flags
   that differ as a set, mark locations of older `UIDVALIDITY`s gone and set
   `last_reconciled_at`. Each returns its row count for `sync_runs`.

Any error writes nothing and ends the run `partial`. A failed reconcile alone
counts as a success for [sync health](#sync-and-concurrency). A folder that
did not sync does not (`store.HealthFolders`): the run extends the streak
unless every such folder has a `folders.last_synced_at` after both
`failing_since` and the start of the previous `ok` or `partial` run
(`SyncStreakOver`); then it ends it. Folders not reached because the
connection was lost for good count as not synced, except at the run's time
limit. Stored folders that the filters select but `LIST` no longer returns are
marked gone with `MarkFolderVanished`.

**Loss alerts.** When a run's reconciles marked at least 10 locations gone,
`finish` (also of a cancelled run, with an uncancelled context) counts the
messages that lost their last present location in the account during the
run (`LostMessages`: gone locations of the account's folders from the
partial index with `gone_at >= sync_runs.started_at`, outside the folders
whose first reconcile ran in it, without a present location in the
account). If
`store.LossAlertDue` holds, `FinishSyncRun` inserts a `loss_alerts` row in
the same transaction as the run. `account_sync_health` holds one state per
account that the notifier compares with what it announced; losses are
events, so they get an outbox of their own with the same lease and retry
columns. `Notifier.Deliver` sends them in its last pass, after the failing
syncs and the failing recurring fills (`smtp_fill_health`). Rows not sent
within 24 hours are given up by the next finished run, so the pending
index stays small without a webhook.

`last_seen_at` is not rewritten for every present location on every run. A
present location was seen at its folder's `last_reconciled_at`, so the API
reports `GREATEST(l.last_seen_at, f.last_reconciled_at)`. When a location
becomes gone, `last_seen_at` is set to that value of the previous run;
when it comes back, to `now()`. `UpsertLocation` clears `gone_at`, for a
`UIDVALIDITY` that returns to an old value.

A message is **gone** for a user when it has locations in the user's IMAP
accounts and all of them have `gone_at` set. The `gone` search filter
starts from the partial index `message_locations_gone_idx` (only gone rows)
and checks each candidate's present locations through
`message_locations_sha_idx`, so it never reads all locations;
`TestSearchFilterPlans` checks the plan. `TestReconcileCost`
(`MAIL_ARCHIVE_BENCH=1`) measures time and peak heap for 100,000 and
500,000 messages, with the IMAP server in a child process.

## Accounts: ownership and changes

Every account has an owner, and every change to an account goes through
one of three store functions: `UpdateAccount` (name, connection, password,
folder filters, enabled), `SetAccountOwner` and `DeleteOrRemoveAccount`.
Each takes an `AccountRef`: the ID together with the owner and the
`version` the caller read. Each runs in one transaction that

1. locks the row (`SELECT … FOR UPDATE`),
2. checks that the account exists, is not removed and still has the
   expected owner (`ErrNotFound` otherwise, exactly like an unknown
   account: the API answers `404`),
3. checks the version (`ErrStale` otherwise: `409`, reload and retry),
4. applies all changes and increments the version.

So concurrent changes are serialized, a change based on an outdated read is
refused instead of overwriting the newer state, a combined change is saved
completely or not at all, and an account handed to another user can no
longer be changed by its former owner. Work that needs the network or the
key (the login check, encrypting the password) happens before the
transaction, never while a row is locked.

| Layer | Responsible for |
|---|---|
| SQL queries for messages, folders, search, status, account lists | Showing only the user's own data (owner filter in every query). |
| Store mutation functions | Owner, version and atomicity of every account change. |
| Web handlers and CLI | Resolving the account (owner-scoped in the web), checking input, calling one mutation, mapping errors to `404`/`409`. |
| Sync lock | Keeping deletes away from running syncs. |

A sync never writes the `accounts` row. Renaming, new connection settings,
filters, enabling and moving therefore do not disturb a running sync and
apply from the next one. Only deleting must not overlap a sync, which
writes folders and messages for the account: `DeleteOrRemoveAccount`
requires the caller to hold the account's sync lock, and a sync reads the
account again after taking the lock, so it skips an account deleted while
it was queued. The web server and the CLI delete with
`RemoveAccountLocked`, which takes the sync lock (`409` if another session
holds it) and runs the delete on the same dedicated connection, as a lock
session does (`locksession.go`): with every other pooled connection held
by writers waiting for the blob lock, a delete that needed a second
connection would wait for ever.

Stored IMAP passwords are bound to the account ID (AES-GCM associated
data), so renaming or moving needs no new encryption. `UpgradePasswords`
converts passwords bound to the old name with compare-and-swap, so it never
overwrites a password set at the same moment.

## Search

`messages.search` is a generated `tsvector` that combines the `simple`,
`german` and `english` configurations over subject, sender and body text,
with a GIN index. Queries use `websearch_to_tsquery` in all three
configurations; subject and sender also match as substrings through
`pg_trgm`. Results are ordered by date and paginated with a keyset cursor
(date, SHA-256), so deep pages stay fast.

**Size.** PostgreSQL refuses a `tsvector` over 1,048,575 bytes. `fitText`
(`internal/store/fittext.go`) runs before the transaction of every write of a
body or an attachment text: a text over 64 KiB goes through `ContentLexemes`
and is shortened by an eighth until its lexemes take at most 900,000 bytes.
The rest is for positions, subject and sender, and for the stemmers of a later
PostgreSQL at a restore. A part of a text can have more lexemes than the
whole, since the parser ignores what is inside a tag, so each shortened text
is checked again. That a text of 64 KiB always fits is measured, not proven.
One check runs at a time per process, and the others wait without a database
connection, so that slow texts do not take the pool from everything else. A
message the store holds is not checked, and its text is not sent: PostgreSQL
would compute the search column before it sees that the row exists. An SMTP
delivery checks once for all its accounts (`FitBody`). Each account then has
`storeTimeout` (2 minutes) for itself, and all of them together
`deliveryTimeout` (10 minutes); after that the sender gets 451, and its next
attempt goes on with the accounts that are missing. At shutdown `Serve` waits
for a delivery it is storing, so it can take that long too; under Docker
`stop_grace_period` ends the process first, and the sender, which got no
answer, tries again.

Recipients and attachment names are not in the `tsvector`. The filters
`from`, `to` and `attachment` are `ILIKE` substring matches with trigram
indexes; `to` uses one index over To and Cc joined by a newline. A partial
index on `(sort_at, sha256) WHERE has_attachment` serves `has:attachment`
without a query. The web UI parses prefixes such as `to:` from the search
field (`web/src/searchSyntax.ts`); the server only sees API parameters.

**Attachment text** is in `attachment_texts`, with its own `tsvector` (the
same three configurations) and GIN index, not in `messages.search`: adding
it there would rewrite every message row and share PostgreSQL's 1 MB limit
of one `tsvector` with the body. A query first runs `AttachmentMatches`:
the messages of the viewer's scope with an attachment whose text matches,
up to 5,000 (`maxAttachmentMatches`). The query arm of the filter (all four
copies in `queries/search.sql`) then also matches `m.sha256 = ANY
(att_shas)`, which keeps a BitmapOr through `messages_pkey`; with more
matches, `att_walk` checks each walked message's attachments through
`attachment_texts_pkey` instead, as `to_walk` does for envelopes. So a
match is per document: all words in the message, or all in one attachment,
negations included. Both arms, and `AttachmentSnippets`, match only through
a location of the scope whose `attachment_text_ok` is set (see
[Attachment text per location](#attachment-text-per-location)); a filter
hold matches as its owner (`OwnerScope`), so the owner's locations decide. There are no trigram indexes on attachment text, so it
matches words, not substrings.

Both listing queries also return `text_match`: the query arm without its
attachment part, in the SELECT list and not in the filter block. For the
page's rows where it is false, `AttachmentSnippets` takes the matching
attachment with the lowest part index (one lookup per hash through
`attachment_texts_pkey`, again limited to the scope's accounts) and its
`ts_headline`, which replace the body snippet; the API names that
attachment as `matchedAttachment`.

The text is extracted by two job kinds (`internal/archive/attachments.go`):
- **`attachment_text`** (key and `message_sha256` = the message,
  `MaxAttempts` 3, the crash-loop guard). The insert sites (sync and
  import, fills, SMTP, the conversion of old fills) enqueue it with
  `PriorityNew` and `RequeueIfRunning` in the transaction that inserts a
  location with `attachment_text_ok` false. The handler first reads the
  message's locations with the flag false (`needed`) and the version of its
  state (`AttachmentIndexState`), and ends when the
  message is done and none is needed; otherwise it reads the file, runs
  `attachtext.Extractor.Message` (also for a done message) and in one
  transaction (`SaveAttachmentTexts`, with the version read) sets the flag on `needed` (the locations first, in id order,
  as a deletion locks them before the message) and writes the state and
  the texts: a copy without a state with an insert-only
  `MarkAttachmentsIndexed`, then the texts after deleting any older ones;
  a copy at version 1 (#127, the add path) with
  `UpgradeAttachmentsIndexed` from 1 to 2, then only the rows of its Office
  parts (`AttachmentText.Office`), without a delete, after its rows and
  within what they left of 20 attachments and 1 MiB
  (`AttachmentTextUsage`; a row already there is kept). For such a copy
  the job asks for Office files only (`attachtext.Options.OfficeOnly`: no
  PDF is read) when no location is needed, and extracts in full when one
  is, so that the time stays that of a message new to the group. A full
  extraction whose insert finds a state of version 1 written meanwhile (an
  older process) takes the add path in the same transaction. Either way
  the second of two writers stores no texts. An unreadable file marks a message that is not
  done as done without text and sets the flags, as it does for a done
  message without searchable text; a done message with searchable text
  fails at once with `message file unreadable`. A copy at version 1 keeps
  its rows: without a location needed it is moved to version 2 as it is;
  with one, and with searchable text, it fails as a done message does. A message deleted
  meanwhile is done (foreign key error). Extraction results (a damaged PDF, a timeout,
  a password) are statuses, not errors; a PDF module that did not compile
  in the process fails the job at once with `extractor unavailable`. PDFs wait for their turn (one per process) without using up the message's 60 s, and one whose caller's deadline passes while it waits is retried (`pdf busy`), not stored as `timeout`. The wait of an HTML attachment for its turn to be converted (`mime.HTMLToText`, two bodies at once per process) does not count either.
- **`attachment_backfill`** (key `v<AttachmentIndexVersion>`, priority
  `PriorityBackfillCursor` = 101). `serve`, `worker` and `reindex` enqueue it
  at start with an empty payload. Each run walks `ListAttachmentPending`
  (`messages_attachment_sort_idx`, newest first by `(sort_at, sha256)`, the
  state's primary key; messages with a queued, running or failed job are
  skipped) from the cursor in its payload, enqueues up to 1,000 children
  with `PriorityBackfill` (100) in that order, and returns `jobs.Continue`
  with the last one as the cursor. Its priority after its children makes
  it run again only when its batch has been claimed, so the queue holds
  about one batch; new mail goes first. A walk that finds less than a batch
  ends it.

- **`attachment_ocr`** (key as `attachment_text`, the message copy;
  priority `PriorityOCRNew` = 10, at most 3 attempts; pklnx/archivum#23).
  The text job enqueues it in the transaction of its texts when one of them
  is a PDF without text and `ARCHIVUM_OCR` is on (`OCRCandidate`), also in
  `reindex`. The handler reads the copy's pending parts
  (`AttachmentOCRPending`: parts with `no_text` and `ocr_version` 0, the
  extraction state's version, the text bytes already stored), calls
  `attachtext.Extractor.OCR` with what the message has left of 1 MiB, and
  `SaveAttachmentOCR` writes, under `lockStoreAccounts` and
  `LockMessageForText`, the recognised text into the row's form (plaintext,
  or sealed with its tokens) only where the row is still `no_text` at
  version 0, and marks every part read at the start tried (with or without
  text, or not reached in the limits). A changed extraction state drops the
  result. A file that cannot be opened fails the job with `message file
  unreadable` and marks nothing tried; a message gone is done.
  An OCR or PDF module that did not compile fails the job at once with
  `ocr unavailable`; `ErrBusy` is retried (`pdf busy`); a message that
  cannot be read to its end stores what was recognised before the break,
  marks only those parts tried and fails with `message file unreadable`.
- **`attachment_ocr_backfill`** (key `ocr-v1`, priority
  `PriorityBackfillCursor`, at most 5 attempts). `serve` and `worker`
  enqueue it at start with OCR on while `CountAttachmentOCRPending` (copies
  in the pending index without a failed OCR job) is above 0. It walks
  `ListAttachmentOCRPending` like `attachment_backfill` (through
  `messages_attachment_sort_idx`, probing the pending index; copies with a
  queued, running or failed OCR job skipped) and enqueues children with
  `PriorityBackfill`. Measured on PostgreSQL 18 limited to 2 cores with
  1,000,000 messages: 52 ms for a batch of 1,000 when one copy in ten
  waits, and about 2 s for a walk over all messages that finds 100.

The OCR kinds run in a pool of their own with one worker
(`cmd/archivum/jobs.go`, `ocrPool`), beside the main pool, which never
registers them; each pool claims only its kinds and opens its own LISTEN
connection. Both modules are compiled one after the other before the pools
claim. `/healthz/jobs` watches only priorities up to `PriorityNew`, so OCR
never degrades it.

None ever writes a `messages` row. `reindex` enqueues the backfill and
runs a pool of the two text kinds with `UntilIdle` until none is due; it
runs no OCR kinds. Raising `AttachmentIndexVersion` extracts everything
again: the backfill gets a new key, and its enqueues then need
`RetryFailed`.

### Attachment text per location

Since 1.6.0 (#539, part 2; migration 00044), whether a customer group can
search a message's attachment text does not depend on what other groups
hold. The texts stay one set per message; each location has
`attachment_text_ok`, and a location shows them only when it is set
(`store/attachmentflag.go`). It is set when

- an extraction started after the location existed: the job reads
  `needed` at its start and sets it on those ids at its end, whatever group
  the location is in by then; or
- at its insert, the location's group (the account owner's; 0 for accounts
  without an owner) already had a location of the message with the flag
  set, or the message has no attachment.

Nothing else sets it, and no move touches it: `SetUserGroup`,
`SetAccountOwner` and the adoption carry it with the locations. The insert
check runs only for messages whose row existed before the save
(`MessagesWithAttachment`, by hash and store) and that have an attachment.
`GroupAttachmentTextOK` then looks for them in the group's own folders
([Lookups of a save](#lookups-of-a-save)). A location inserted with the flag false queues the job in the
same transaction with `RequeueIfRunning` (see [Background
jobs](#background-jobs)): the `EnqueueJob` takes the job row's lock, so it
is ordered against `FinishJob`, and a run that read `needed` before the
location existed runs once more. The conversion of fills from before #112
copies locations within one account and takes the flag of a copied
location in SQL (`ConvertLegacyFillBatch`). `TestAttachmentTextWriters`
fails for a statement that inserts locations without naming the column.

**Cost.** For a batch of 100 known messages with attachments,
`MessagesWithAttachment` and `GroupAttachmentTextOK` together took 10 ms with
40 folders in the group, 19 ms with 400, 21 ms with 1,500 and 38 ms with
5,000 (group 0); the measurement is the one in
[Messages new to the customer group](#messages-new-to-the-customer-group),
part 2. The lookups run only for messages the account's store already held;
a batch of new mail needs no `GroupAttachmentTextOK`.

**Invariant and repair.** Every location with the flag false belongs to a
message whose job is queued, running or failed, or that is not done at
the current version (the backfill's). A process of a version before 1.6.0
can break it after the upgrade: it inserts locations with the column's
default false without a job, and ends a job done without setting flags.
`RepairAttachmentText` checks the invariant against the data at the start
of every process that runs a job pool (`serve` with workers, `worker`)
and every 15 minutes there (`attachmentRepair` in
`cmd/archivum/jobs.go`), and once at the start of `reindex`'s
attachment pass (`reindexAttachments`): it sets the flag on false locations of
messages without attachments, and queues the job at `PriorityBackfill` for
every done message with a false location and no queued, running or failed
job. Both walk the partial index `message_locations_attachment_pending_idx`
(`WHERE NOT attachment_text_ok`), which in steady state holds only
locations whose job is pending or failed. Measured on the target: a pass
over 10,000 false locations of done messages without a job takes 11.5 s
and queues them, one `EnqueueJob` per message in transactions of 1,000;
the next pass, with their jobs queued, takes 47 ms.

**Failed jobs** stay failed for every group: `EnqueueJob` leaves them
alone, the repair and the backfill skip them, and only `jobs retry
attachment_text` queues them again, so a message whose extraction crashes
the process is still claimed at most three times in all. The same holds
for `attachment_ocr` and `jobs retry attachment_ocr`: the OCR backfill
skips a failed copy and `status` does not count it as pending.

## Conversations

`thread_id` is the first `References` ID, else `In-Reply-To`, else the own
`Message-ID` (`archive.threadID`). Queries group by the thread key
`COALESCE(thread_id, thread_tag, sha256)`, so a message without IDs is its
own thread, and use `messages_thread_idx` on that key with
`(sort_at, sha256)`. `thread_tag` is the keyed tag of a sealed row's thread
ID ([Content encryption](#content-encryption)); it is NULL on every
plaintext row, where the key is the one of before. The
thread ID depends only on the message bytes, which fits the global
deduplication: the row is shared, only its visibility differs per user.
There is no subject threading and no tree walk, so cycles cannot occur.

The message view adds one hop of direct links that need no common thread
ID: the parent (`message_id = in_reply_to`) and the replies (their
`in_reply_to` or `reference_ids` name the message). Every query uses the
owner predicate of the listings, so another user's reply to a shared
message is never listed or counted. `ListConversation` reads the linked
messages first, through indexes over the whole archive. It drops those in
stores the scope's accounts cannot have locations in, and checks the rest by
hash, once per message. A window function hands the result to the other
copies of the hash; a join would grow with the square of a long thread when
the statistics are old. So linked messages outside the scope still cost
work: their rows, and in a store the scope uses also the locations of all
copies of the hash. An index that ends this would have to hold every link
per account, and every intake would pay for it (pklnx/archivum#264). `GetConversation` reads these
values from the opened message and passes them, with their tags for sealed
rows ([Search and holds on tokens](#search-and-holds-on-tokens)).

The grouped list (`SearchThreads`) walks the date order and keeps a message
only if no newer message of its thread passes the same filters
(`NOT EXISTS` over the thread index), so it stops after a page like the
plain list. `CountThreadMatches` counts the matches for the rows of a page.
sqlc has no fragments, so the filter predicate exists four times in
`search.sql`, between `filters:begin` and `filters:end` comments;
`TestSearchFilterCopies` keeps the copies equal and
`TestSearchThreadsParity` checks grouping against the plain list.

## Audit log

`internal/store/audit.go` writes the [audit log](../guide/audit-log.md). There
are two ways to write an entry:

- `Store.Audit` writes it on its own. Reads, searches, exports and manual
  syncs call it after the request is checked and before any data is sent
  or work is queued, and stop if it fails (`ErrAuditUnavailable`, `503`).
- `store.WithAudit(ctx, entry)` hands the entry to the next transaction of
  `inTx`, which writes it after the change succeeded and before the commit.
  Only one transaction writes it, and the store method may complete it
  inside (the user of a passkey login, the ID of a new account). Changes and
  logins use this: no change without its entry.

In `internal/web`, `auditEntry(r, action)` fills the actor, user, client
address and user agent; in the CLI, `cliEntry(action)` fills the operator.
A new event needs one of the two calls and a case in the tests that check
exactly one entry per event (`TestAudit*`, `TestCLIAudit`).

Partitions are created ahead by `audit_log_ensure_partitions` (migration,
`serve` hourly, every command, and on a missing partition). There is no
default partition: rows in it would block creating that month later.

## Background jobs

Work that runs after the transaction that caused it, in `serve` or in a
separate `archivum worker`, is a row in `jobs` (migration 00032; queries
in `internal/store/queries/jobs.sql`, the pool in `internal/jobs`). Its own
implementation, no library; it generalizes the leases of `loss_alerts` and
`account_sync_health`.

- **States.** `queued` → `running` (a claim) → `done`, back to `queued`
  (a retry, a release at shutdown, a continuation) or `failed` (attempts
  used up, or `jobs.Permanent`). `done` rows are removed after 24 hours by
  each pool, hourly; `failed` ones stay until `jobs retry` or until their
  message is deleted (`message_sha256` cascades).
- **Idempotent enqueue.** `(kind, key)` is unique; the key is an identifier
  (a SHA-256, `v1`), never content. Enqueueing again keeps a queued row and
  only moves it forward (lower priority, earlier `run_after`; a pending
  retry keeps its time), queues a done row again with the caller's payload
  and `attempts = 0`, and leaves running and failed rows alone (failed ones
  unless `RetryFailed`). A job enqueued with `RequeueIfRunning` (opt-in:
  `attachment_text` from a save, the split and separation jobs,
  `content_crypt` from a switch or a rekey) gives a running row only
  `requeue = true` and the lower priority. `FinishJob` then queues it again
  at once with `attempts = 0`; `RetryJob` queues it again at once too and
  takes the failed attempt back, as a release does, so that reruns never use
  up a job's attempts (#116); both wake the pools. `RetryJob` reads the flag
  in its UPDATE, so a rerun committed while it waits for the row is seen. A
  permanent error or used-up attempts still fail the job, and a failed job
  stays failed. A lost lease (a crash is never rerun at once), a release
  (the rerun is this one) and a continuation (queued at once anyway) clear
  the flag. `store.EnqueueJobs` runs in a transaction of its own;
  `enqueueJobs` runs in the caller's, so a job is queued together with
  what caused it. For a message new to the archive the key is new, so the
  insert meets no conflict and the save waits for nothing. A save that
  queues the `attachment_text` job of a message the archive already held
  (a location without the flag, see [Attachment text per
  location](#attachment-text-per-location)) updates that message's
  existing job row and holds its lock until the save commits: a
  `FinishJob` of that row, or another save or backfill batch that queues
  it, waits for it. Saves take these rows in hash order (`sortBatch`), the
  attachment backfill newest first, so a save and a backfill batch that
  share two such messages, which are not done yet, can deadlock: PostgreSQL
  aborts one of them, and the sync, import or fill batch is retried at its
  next run, the backfill by the queue; nothing is lost. This can happen
  only while the backfill runs, after an upgrade or a new
  `AttachmentIndexVersion`.
- **Claim and lease.** `ClaimJobs` takes due rows of the pool's kinds by
  `priority, run_after, id` with `FOR UPDATE SKIP LOCKED`, sets a random
  lease token per claim and `lease_until` = now + 60 s on the database's
  clock, and counts the attempt **before** the handler runs. A heartbeat
  extends the leases every 20 s in one statement; a job missing from its
  result lost its lease (it expired and was taken over, or its message was
  deleted): its handler's context is cancelled and its result dropped. Every
  finish, retry, release and continuation checks the lease token.
- **Crash-loop guard.** A process that dies during a handler (an OOM kill)
  keeps the attempt. Its lease expires, and `ReapExpiredJobs` (before each
  claim, and when the dispatcher wakes at the earliest foreign
  `lease_until`) retries it with code `lease expired`; after `MaxAttempts`
  the job is `failed` and never claimed again. A pool reaps only its own
  kinds, and with `ARCHIVUM_OCR=off` no pool has the OCR kinds. The main
  pool of such a process therefore also reaps them (`Pool.ReapOnly`) but
  never claims them, so that a job a dead OCR pool left `running` does not
  hold its row in the split (pklnx/archivum#193).
- **Retry.** A handler error queues the job again after
  min(first × 2^(attempts − 1), cap) × [0.5, 1) (equal jitter, so restarted
  pools do not retry in step); defaults 30 s and 1 h. `last_error` is a code
  (`internal`, `panic`, `timeout`, `db <SQLSTATE>`, `blob unreadable`,
  `lease expired`, or a kind's `jobs.Code`), never the error text, which is
  logged with the job ID, kind, key and attempt.
- **Priorities.** `store.PriorityNew` (0) for work caused by new mail,
  `store.PriorityBackfill` (100) for older mail. `/healthz/jobs` degrades
  only when a `PriorityNew` job has been due for 30 minutes.
- **Done with a code.** A handler that ends a job without doing its work
  returns `jobs.Done(code)`: the job is `done`, with the code in
  `last_error` (`recipient_gone` of `notify_mail`).
- **Continuation.** A handler that did part of its work returns
  `jobs.Continue(payload)`: the job is queued again at once with the new
  `payload` (a cursor, at most 1 KiB) and `attempts = 0`, as a new job.
- **At least once.** A job can run twice (a lease that expired while its
  handler still worked, a crash after the work but before the finish).
  Handlers must be idempotent.
- **The pool.** One dispatcher and at most `ARCHIVUM_JOB_WORKERS`
  handlers (0-8, default 1); it claims only as many jobs as it has free
  slots. It sleeps until a notification, a free slot, the next due time
  (`NextJobDue`: the next `run_after` of its kinds, or the next lease of its
  kinds or its reap-only kinds that another process holds) or the 5-minute fallback poll. At shutdown it stops
  claiming, cancels the handlers and waits: a handler that returned the
  cancellation is released (queued at once, the attempt taken back), other
  results are recorded, all within 5 s. If the database is gone, the lease
  expires and the attempt counts.
- **Queued again at start.** `serve` and `worker` queue two sorts of jobs
  again (`failedJobsAtStart`), each with its cursor: those that failed or
  wait with the code `db 54000` (`RequeueTooLongJobs`), since before 1.16.1
  a text too big for the index failed them each time, and every failed
  `content_crypt` job, without which an account stays at "enabling" or
  "disabling".
- **Wake-up.** `LISTEN mail_archive_jobs` on a connection of its own
  (`application_name` `mail-archive jobs listener`), reconnected with a
  backoff of 1-30 s and followed by one pass. Its goroutine only reads
  notifications and wakes the dispatcher without blocking (a channel with a
  buffer of one), so PostgreSQL's notification queue cannot fill from this
  process. Senders of `NOTIFY`: `EnqueueJobs` and `enqueueJobs` (once per
  kind per transaction; PostgreSQL merges duplicates, so a sync batch wakes
  the pools once: sync, fill and SMTP batches, the attachment backfill's
batches, `reindex` and the start of `serve` and `worker`) and
`RetryFailedJobs` (`jobs retry`). `NOTIFY` makes the
  commits of the transactions that send it take turns database-wide; they
  are short. With a pooler in transaction mode `LISTEN` does not work; the
  poll covers it.

**Adding a kind:** register a `jobs.Kind` (name `^[a-z][a-z0-9_]{0,39}$`,
handler, `MaxAttempts`, retry delays) in `jobRegistry`
(`cmd/archivum/jobs.go`), so that `serve` and `worker` run it; enqueue
with `Kind.NewJob(key, priority)` through `store.EnqueueJobs`, or
`enqueueJobs` in the transaction that causes the work. Use `message_sha256`
for a job about one message. Return `jobs.Permanent` for errors a retry
cannot fix and `jobs.Code` to name an error in `last_error`. Tests register
their kinds in the test only.

## Alert mail

Alert mail (#397, part 5; `internal/alertmail`, migration 00045) goes to
admins with a confirmed address (`user_notify_emails`, one row per user who set one; not columns on `users`, whose rows the store reads with every column, so that `status` keeps working while the migration is pending). It hangs off the
notifier, so webhook and mail share the outboxes
(`account_sync_health`, `smtp_fill_health`, `loss_alerts`,
`storage_states`) but fail independently:

- **Mail's own state.** The claims (`ClaimNotifications`,
  `ClaimFillNotifications`, `ClaimLossAlerts`, `ClaimStorageNotifications`)
  serve the webhook only and follow its delivery state (`notified_state`,
  `notified_seq`, `notify_next_at`). Mail keeps its own state beside it:
  `mailed_state` on `account_sync_health` and `smtp_fill_health` (what the
  last mail said), `mailed_seq` and `mailed_state` on `storage_states` (the
  last transition mailed and the state that mail announced, NULL before the
  first; migration 00051, pklnx/archivum#13), and `mail_enqueued_event` on
  `loss_alerts`, which also records the last event mailed in the other
  three.
- **Enqueue.** With `Notifier.Mail`, `Deliver` runs `deliverMail` after
  every webhook pass, also after a failed request and without a webhook;
  it is the only path that enqueues alert mail. `EnqueueDueSyncMail`,
  `EnqueueDueFillMail`, `EnqueueDueLossMail` and `EnqueueDueStorageMail`
  lock the rows whose mail is due by the mail's state alone (`FOR UPDATE
  SKIP LOCKED`, no lease, batches of 50) and, in the same transaction,
  insert one `notify_mail` job per recipient (`AlertMailRecipients`:
  admins, not locked, address confirmed) and move the row's mail state on.
  Due means: a streak at the threshold with `mailed_state` ok, or an ended
  streak with `mailed_state` failing; a loss alert younger than 24 hours
  without `mail_enqueued_event` (read through `loss_alerts_created_at_idx`);
  `event_seq` above `mailed_seq` and `state` distinct from `mailed_state`,
  where a scope back at `ok` counts only after an earlier mail of it
  (`mailed_seq > 0`). So a failing webhook neither holds mail back nor adds
  any (a short failure after a mailed recovery is no news to mail), and a
  change undone before a pass saw it is not mailed, also after an earlier
  mail of the same state (`warn` mailed, then `ok` and `warn` unseen). That state
  update is what keeps an event from being mailed twice; the job key
  `<event id>:<user id>` and the insert-only `EnqueueJobOnce` (`ON CONFLICT
  DO NOTHING`, unlike `EnqueueJobs`, which queues a done job again) are a
  second guard while the job exists. With no recipient a pass still moves
  the state on, so turning mail on announces the current state once and an
  admin who confirms later gets only later changes. The payload
  (`store.AlertMailPayload`) holds IDs, figures and the level, never names.
- **Delivery.** The `notify_mail` kind runs in a pool of one of its own in
  the process that runs the notifier: `serve`, and `sync` at its end
  (`UntilIdle`, 2.5 minutes). The worker does not register it and needs no
  relay password. The handler reads the recipient again
  (`AlertMailRecipient`; gone: `jobs.Done("recipient_gone")`), reads the
  names, builds the text in the recipient's language and sends it
  (`Sender`: dial 15 s, each command 30 s through a connection that caps
  every deadline, 2 minutes in all, all below the job lease that the
  heartbeat keeps). `4xx`, timeouts and network errors are retried (10
  attempts, 1 minute doubling to an hour); `5.1.x` at `RCPT` unconfirms the
  address (`BounceNotifyEmail`, only if it is still the address that
  bounced); other `5xx` fail the job. The job's code and the logs carry the
  reply code only.
- **Recipient and link.** The text and link of a mail about an account
  depend on the recipient (`AlertMailAccountNames` returns the owner,
  `alertmail.Alert.Own`; pklnx/archivum#14): the owner's mail opens the
  account on their accounts page by name, which is unique among one
  owner's accounts (`accounts_owner_name_key`); any other admin's mail
  links to the owner's page under Users (`?view=users&id=<owner>`, user
  names are unique), which shows the count of failing accounts, and says
  that the error is on the owner's accounts page. A loss mail about
  another user's account links to the web UI.
- **Addresses.** `user_notify_emails.notify_email` is the active address
  (confirmed, or unconfirmed after a bounce); `notify_email_pending` is a
  new address waiting for its code, with its language (migration 00051,
  pklnx/archivum#15). The code columns belong to the pending address
  (a CHECK keeps a code only beside one). Setting an address writes the
  pending one and leaves the active one, which keeps getting alert mail;
  confirming swaps them in one `UPDATE`; `DELETE
  /api/profile/notifications/pending` cancels the pending one; removing
  clears both. Recipients and the bounce guard read the active address
  only.
- **Codes.** The web server mails a confirmation code synchronously in the
  request (`PUT /api/profile/notifications`), so the code never sits in the
  queue; only its SHA-256, bound to the user, is stored. Every entered code
  first counts a try in a statement of its own (`CountNotifyEmailCodeTry`,
  conditional on the limit), so tries sent at the same time cannot pass the
  limit of 5.

## Storage usage

What counts is **message bytes**: the plaintext size of each unique
message (`messages.size`), counted once however many folders and accounts
hold it. Migration 00041 holds the schema; the code is in
`internal/store/storage.go` and `queries/storage.sql`, the jobs in
`internal/jobs/storage.go`, the schedule in `cmd/archivum/jobs.go`.

| Figure | How exact | Where |
|---|---|---|
| Instance (messages, bytes) | exact at all times | the counters: `storage_counter_base` plus `storage_counter_deltas` |
| Customer group (messages, bytes, each stored copy once) | exact after each snapshot, then an upper bound with two exceptions (below) | the snapshot in `storage_usage_groups`, plus `storage_group_deltas` |
| Account (messages, bytes, exclusive bytes) | as of the last snapshot | `storage_usage_accounts` |

- **Counters.** Statement triggers on `messages` (`AFTER INSERT` and
  `AFTER DELETE` with transition tables) append one delta row per
  statement. An `INSERT … ON CONFLICT DO NOTHING` lists only the rows it
  inserted, and a rollback takes the delta with it. Writers never update a
  shared row, so they never wait for each other. `StorageTotals` reads the
  base plus the deltas in one statement. A row trigger
  `BEFORE UPDATE OF size, sha256 … WHEN …` refuses a change of either
  column; updates of the search columns do not run it.
- **Group deltas.** Every save that adds locations calls
  `recordGroupUsage` in its transaction, after the location writes: the
  message rows the save inserted are copies in the account's store, so the
  group's figure grows by exactly their sizes, in one delta row. It reads
  nothing, so its cost never depends on the group's folders or on what
  other stores hold (#35, part 2; before, `GroupHeldMessages` probed the
  group's folders per hash). Callers: `saveBatch` (syncs), `saveIntoJournal` (fills and journal
  imports) and `ReceiveMessage` (SMTP). `TestGroupUsageGuardSQL` and
  `TestGroupUsageGuardCallers` keep every writer of `message_locations` on
  this path or on the exempt list (`ConvertLegacyFillBatch`, which adds no
  hash new to the account). Two saves that add the same message to two
  accounts of one group at the same time may both count it, and deletions
  (retention, purges) lower a group's figure only at the next snapshot: so
  between snapshots the figure is an upper bound, with two exceptions until
  the next snapshot (#397 revision 4, point 5). Right after a user or
  account moves between groups (or the adoption), the groups show the moved
  bytes only from the snapshot the move requests, except a save whose
  probe found the message in an account that moved out of the group
  before the save committed: that save leaves the group too low after
  that snapshot, and only the next snapshot after the save repairs it,
  at the latest the hourly one. And a message whose only other copy in
  the group is deleted while it is being added is missing, one message
  per such race.
- **Locks of a save.** Every save first locks its account and the account's
  owner `FOR KEY SHARE` (`lockAccountGroup`), before the folder lock, and
  reads the owner's group. Moving a user to another group (`SetUserGroup`,
  `FOR UPDATE` on the user), changing an account's owner
  (`SetAccountOwner`) and the adoption of unowned accounts by the first
  user (`LockUnownedAccounts`, `FOR UPDATE`) therefore wait until the open
  saves of that owner or account end, and a save that starts during a move
  waits for it and then reads the new group. `KEY SHARE` conflicts with
  `FOR UPDATE`, but not with an update that changes no key and takes no
  such lock first. So these wait for the open saves too: everything that
  goes through `lockUser` (logins with a password, a 2FA code or a passkey;
  changes of the password, 2FA and passkeys), a change of the language or
  region (`UpdateProfile`), and every edit and the removal of an account
  (`LockAccount`). Locking or demoting a user waits for the saves of all
  unlocked admins (`keepAnAdmin`). These do not wait: a refreshed or
  refused OAuth token, an account password encrypted again
  (`ReplacePassword`), a renewed password hash (`RehashUserPassword`), a
  promotion to admin, an unlock, and a change of the alert address (`FOR NO
  KEY UPDATE`).
- **Order of the users' rows.** Every transaction that locks more than one
  `users` row takes them in one order: the unlocked admins first, then the
  other users, by id within each (`keepAnAdmin` takes all unlocked admins
  by id before any other user row). `DeleteUser` takes the table lock on
  `message_annotations` before the first of them
  ([Tags and notes](#tags-and-notes)). `lockOwnerAndActor` does so for a user
  and the acting user (revoked_by, `FOR KEY SHARE`), and `LockUserGroups`
  (`FOR SHARE`) for the owner and the reader of a share, a grant, an
  address access or a hold, and for the acting user of `SetAccountOwner`,
  the creator of a hold and the creator of an address access.
  `keyShareUsers` (`FOR KEY SHARE`) takes the acting user, in
  `ConfirmPurge` also the owner, before the first row that names them:
  `ConfirmPurge`, `ReleaseLegalHold`, `CreateSMTPCredential`,
  `RevokeSMTPCredential` and `ConfirmDeletionRun`. Saving an account from
  an OAuth flow takes the user before the flow, and an auditor's login
  takes the user before the grant. `BeginOAuthFlow` deletes the expired
  flows before its transaction, so it holds no other user's flow when the
  new one locks its user.
  `DeleteUser` clears the SMTP credentials and legal holds that name the
  user twice itself, before the `DELETE`: two `ON DELETE SET NULL` actions
  on one row would make PostgreSQL check the row's other foreign keys again
  and take its account after the users.
  Just before the `DELETE` it locks the user's device rows, so that no
  refresh is under way, and keeps the hashes of their refresh tokens in
  `removed_user_tokens` until they expire (`keepRemovedUserTokens`).
  Each statement reads the rank from its own snapshot; if an admin is
  promoted, demoted or locked in between, the order can be wrong for that
  moment and costs one 40P01. A path that locks only one user row
  (`lockActor` in an account delete, `RevokeGrant`)
  is in the order by itself: it is the only user row of its transaction
  (or every user row taken after it ranks after it), and it comes before
  any grant row. `FinishPurge` calls `lockActor` after it locked the purge
  row; that is safe only because its actor is always the CLI, also when the
  server resumes a purge, and `lockActor` does nothing for the CLI. A web
  caller would have to lock the actor before the purge row. After the users
  come the grant rows.
  Three known cases can still deadlock; each costs one failed call at
  worst, and in none does a path lock its acting user too late:
  - `SetUserGroup` from the command line against the removal of an
    auditor: the removal revokes the auditor's grants and its foreign key
    actions then update them again, so it wants the grant's owner after the
    grant; the command line has no acting user whose lock would separate
    the two.
  - `SetSessionGrant` against the delete of an account that ends both the
    old and the new grant: the switch holds the session and wants the new
    grant, the delete holds both grants and wants the session.
  - `CreateUser` against the removal of the user who completed the setup,
    if the new user has the same name: it holds `instance_state` and waits
    for the name, the removal wants `instance_state`.
- **Version of the credentials.** `users.two_factor_version` is, despite its
  name, the version of all of a user's credentials: a new password, a lock,
  a removed passkey and every change of 2FA increment it under the user's
  row lock and delete the pending 2FA challenges and passkey ceremonies
  (`endPendingLogins`). Two changes of 2FA leave the ceremonies: starting a
  setup and new recovery codes. A login reads the version together with the
  password's hash, a password or code confirmed in a session together with
  the session (`Session.TwoFactorVersion`), so before the body, which the
  client can hold back. Both pass it to the store method that stores the
  result (`StartSession`, `CreateAPIKey`, `BeginPasskeyRegistration`,
  `CreateDeviceAuthorization`, `CreateGrant`, …), which compares it under
  the same lock and stores nothing when it is stale
  (`ErrCredentialsChanged`).
- **Refresh requests.** A move, the adoption, the end of a purge
  (`FinishPurge`, `CancelPurge`), of a deletion run and of an import,
  `restore-dump` and `RequestUsageRefresh` bump
  `storage_refresh_requests.seq` and enqueue `usage_refresh` (also a
  failed one) in their transaction, last.
- **`storage_fold`** (every 5 minutes, and at the start of a job pool)
  takes the storage advisory lock for its transaction, adds the counter
  deltas to the base and the group deltas to `added_*` of their group's
  row, and then enqueues `usage_refresh` while
  `storage_refresh_requests.seq` is above `storage_snapshot.covered_seq`.
  A request is therefore covered within about two fold periods (about 10
  minutes) while a job pool runs, no retry backoff is pending and a job
  slot is free: the fold's check can fall between a snapshot's last read
  of `seq` and the end of its job, and the refresh itself runs at
  priority 50 behind new mail's priority-0 attachment-text jobs, so with
  one worker a large import can delay it longer. A refresh that failed
  in the last hour is left alone by the fold.
- **`usage_refresh`** (hourly, on request, and at the start of a job pool
  while no snapshot exists): on a connection of its own it takes the
  storage advisory lock for its session, folds, and then, in one
  `REPEATABLE READ` transaction, reads `seq` with a plain `SELECT`, writes
  every account's and group's figures in one statement (hash aggregates
  over `message_locations ⋈ folders`; the sizes come from the covering
  index `messages_sha_size_idx` by an index-only scan, not from the message
  heap), compares the counters with an exact count (a difference is logged
  as an error), deletes the group deltas it saw and writes
  `storage_snapshot` last, with that `seq` as `covered_seq`. If `seq` grew
  meanwhile, or the transaction failed with `40001` (an account or group
  changed during it), the job runs again at once (`jobs.Continue`).
  `work_mem` is 32 MB, so each hash node may use up to 64 MB
  (`hash_mem_multiplier` 2, PostgreSQL's default) before it spills; each
  statement may take 5 minutes.
- **Priority.** Both jobs run at `store.PriorityStorage` (50): after the
  work of new mail and before backfills, so that a long attachment
  backfill does not hold back a requested snapshot.
- **No per-user figures.** Usage is shown per instance, group and account
  (`./archivum usage`). The measured costs are in
  [Hardware and budgets](../guide/operations.md#hardware-and-budgets).

## Storage quotas

The gate is `internal/quota` (#397, part 2): `quota.Gate`, one per process
that stores mail (`serve`, and `./archivum sync`, `./archivum import`, `./archivum account
fill`), on `store.StorageGateFigures` and `store.TransitionStorageState`
(`internal/store/quota.go`). The settings are `config.Storage`; group quotas
are `customer_groups.quota_bytes`, the states `storage_states` (00041).

- **Read.** Every 10 seconds (`serve` runs `Gate.Run`; the commands read
  when they check after that time) one statement reads the instance's exact
  bytes, each group's figure (snapshot, folded and open deltas, as in
  `GroupStorageUsage`), the quotas, the persisted states and whether a
  snapshot exists, plus `statfs` of the data directory. The store tells the
  gate after every committed save what it added (`SetWriteObserver`;
  `recordGroupUsage` returns the bytes new to the group, an upper bound for
  the instance too); the gate adds these local bytes until its next read.
  Before that, each writer counts the files of its open batch as pending
  (`Gate.Pending`: `Add` at `Blobs.Put`, `Settle` when the batch is saved,
  fails or is dropped), so a sync, fill or import stops within one message
  of a limit. A refusal while files are pending saves the batch and asks
  again (`folderWriter.admit`, `journalImport.admit`), so duplicates never
  pause a sync or an import.
- **States.** `quota.Thresholds.Next` is the state machine: up to the level
  a figure reached, down only 1 % of the quota below a threshold.
  `disk_low` is the instance's, entered below the reserve and left 1 % of
  it above. The effective state of a group's account is the worst of the
  group's (only with a quota and after the first snapshot), the
  instance's and the disk's.
- **Transitions** are written by the gate that holds the storage state
  writer lock (`store.StorageWriter`, a session-level advisory lock on a
  connection of its own outside the pool, like `LockMigrations`; a held
  lock is checked at every read and taken again when its session ended):
  `serve` takes it at its first read and holds it for its run
  (`Config.ClaimWriter`); a command's gate tries it only for a read with a
  transition to write, so it writes only while no `serve` runs, and reads
  once more at its end (`finalStorageRead`). While `serve` runs, the
  commands decide in memory, so a command with other limits cannot flip
  the persisted state. `serve`'s gate wakes the notifier after each
  transition (`Config.OnTransition`); without `serve`, `./archivum sync` sends
  the `storage` alerts (part 3) at its end. They come from the database
  figures alone: under
  `SELECT … FROM storage_states … FOR UPDATE` the scope's figures are read
  again (and `statfs` for the instance), and the row is updated with
  `state_since` and `event_seq + 1` only if the state changes. Event IDs are
  `storage:<instance|group id>:<event_seq>` (`store.StorageEventID`). The
  local bytes never reach the database.
- **Enforcement.** `Gate.Admit` (below full) is asked by the sync runner's
  schedule, at the start of a sync, fill or import, and in the fetch sink
  and the import loop before each `Blobs.Put`; a refusal from a sink is
  `imapsync.Stop`, which closes the IMAP connection instead of draining the
  rest of the answer. The SMTP server asks `Gate.State` (`Deferred`:
  overflow or worse) at `RCPT` (step e, with the group from
  `LookupSMTPAddress`) and again at the start of `DATA`. Accounts carry
  their owner's group (`Account.GroupID`, `SMTPRoute.GroupID`,
  `SyncHealth.GroupID`, `FillHealth.GroupID`) from a join in the same
  statement. The web server answers manual syncs `409 storage_full` and
  lists paused accounts in `/healthz/sync`.

## Offline copies: the change log

The server side of offline copies on devices (#245): the log, the scope, the
cursor and the epoch (migration `00060_offline_changes`,
`internal/store/offline.go`, `offline_feed.go`), and the routes under
`/api/offline/` (`internal/web/offline.go`; the protocol is in
[JSON API](../reference/api.md#offline-copies)).

**Access.** `accessOffline` in the route table: a device token with `read`
whose row has `offline_copy`. The confirm page alone sets that, with its
field `offlineCopy`, when it shows the text that names the offline copy; the
app's request has no such parameter. Sessions, API keys and auditors get
`403`.

**Audit.** The walk's first page writes `device.sync_start` before it is
sent, and fails closed. Only the server makes `after` values, so no walk
starts without the entry. An `after` value does not expire: it stays good
until the next epoch, and the scope is checked on every request, so a value
kept for long opens nothing the user may no longer copy. Further pages, the
list of accounts and the feed write none: `devices.feed_at` holds the last
check. The bulk fetch writes
`device.sync_batch` per answer, see below.

**Scope.** `offlineScope` holds the user's own accounts, removed ones
included, without the encrypted ones (content encryption not `off`) of a
customer group with `no_offline_copies`. Shares and access by address are never in it. It is
read in the snapshot of each request; nothing stores a copy of it. An
account's tag in the feed is a hash over its whole object in
`GET /api/offline/accounts` (`offlineAccountTag`).

After an account moved to another user, the new owner's next page can hold
removals for mail that left the account before the move. They have the
location ID only, which says nothing about the mail; that is accepted.

**The log.** Triggers write a row of `offline_changes` in the transaction of
the change. An entry is a hint: the reader takes the state from the tables,
so an entry too many does no harm. Kind 1 names a location and its account,
kinds 2 (index data) and 3 (attachment texts) a stored copy, kind 4 a
user's own [tags and note](#tags-and-notes) on a message. Text entries
are joined to locations when read: spreading them while writing could miss a
location that another transaction is inserting. Kind 3 is joined only to
locations with `attachment_text_ok`. An account a trigger cannot resolve
fails the statement.

| Event | What a device learns |
|---|---|
| New mail by sync, import, SMTP or fill | The location, also when it holds the message already |
| Flags, gone on the server or back, new UIDVALIDITY | The location |
| Retention, purge | A removal per location |
| Store split or separation | The location, with the same tag |
| New index data, extraction or OCR | The locations of that copy with a new tag |
| Attachment text released for a location | The location with a new tag |
| Recipients added to an envelope, envelope sealed or opened | The location with a new envelope value |
| Account moved, adopted or purged, group setting, encrypted account | The account list (the scope), without entries of its own |
| A user's own tags or note new, changed or gone | The locations of the message with a new value, only on that user's devices with the scope `annotate` |
| Share, access by address, legal hold | Nothing |

`offlineWriters` (`offline_guard_test.go`) names the event for every query
that writes the five tables, and `offlineColumns`
(`offline_columns_test.go`) has a decision for each of their columns. A new
query or column fails those tests until it has one.

**Text tag and envelope value.** The tag (`textTag`) is a hash over the
versions of a copy's index data and, for a location with
`attachment_text_ok`, of its attachment texts, plus `created_at` for a
message without a date. Same message and same tag: same text, with two
exceptions: the cut of an attachment with status `truncated` can differ, and
text stored before 1.16.1 can lack the blanks `mime.IndexText` adds or be
longer than `fitText` allows (neither a
new index version nor a content conversion changes it later). The envelope value
is a hash over the epoch, the location's SHA-256 and `envelopes.revision`,
since a restore gives out location IDs and revisions again.

**Cursor.** A position is a transaction ID and an entry ID. A request reads
in one `REPEATABLE READ` snapshot and stops before the oldest open
transaction (`pg_snapshot_xmin`): everything below it has ended, so a late
commit is delayed, never skipped. A long transaction anywhere on the
PostgreSQL server delays the feed; `Server.housekeep` warns when a change
has waited 15 minutes (`OfflineFeedWaiting`). At the end of the log the
position is that bound, not the last entry, so a user without changes keeps
a fresh cursor. A page has up to 1,000 entries that concern the user. It
reads text entries only of the stores the scope's locations can be in, up to
100,000 per request, and up to as many entries about the user's own tags and
notes. A page that reaches one of these limits ends at the last entry read,
or at the first of the two places. Both kinds are read in steps
(`messageEntries`), first what fills a page and then ten times as many each
time, and the feed reads each location once per page, however many entries
name its message. The cursor is sealed with the secret key together with its
device and epoch.

`checkCursor` refuses a cursor (`ErrResyncRequired`) in this order: it does
not open or is another device's; it is of another epoch; it is ahead of the
position handed out to the device or of the transaction counter; it is at or
below the pruning horizon. The third case means that the database was set
back and sets a new epoch, which every device pays for with a full sync, so
only a cursor that passed the first two gets there. `savePosition` writes
the position to the device's row before the answer goes out, and only while
the epoch it was read in is still the feed's.

**Epoch.** A random UUID; a new one refuses every cursor. `restore-dump` sets
it as the first step of its reconciliation, `serve` when `identity` (the
cluster's system identifier and the database's OID) differs, and
`device-feed reset` on request; these also empty the log and reset the
horizon, which can lie ahead of another cluster's transaction counter. A
cursor ahead of the database changes the epoch only. Each new epoch leaves
one log line with its reason.

**Pruning.** `Server.housekeep` deletes entries older than 70 days in
batches of 10,000 (`PruneOfflineChanges`) and raises the horizon in the same
transaction, never past the oldest open transaction. A device ends after 60
days without a refresh, so none that still works falls behind.

**Locks.** The triggers only insert, without foreign keys, and take no lock
on users, accounts or groups. A new epoch and the pruning lock the row of
`offline_feed` first and never touch devices.

## Offline copies: the bulk fetch

`POST /api/offline/content` and `POST /api/offline/raw`
(`internal/web/offline_bulk.go`, `internal/store/offline_bulk.go`) give a
device the mail that the feed names. The server keeps no state of a copy: a
device asks for what it lacks.

**Access.** `accessOffline`, as for the feed. `offlineFetch` reads in one
snapshot whether the device still works (a request can have waited a
minute), the scope and the rows. The scope never comes from the cursor or
the device. Texts and envelopes are selected by location through the
scope's accounts; envelopes only through its own `smtp` accounts, not
through `Scope.envelopeIDs`, which also names accounts that can only be read
online. A SHA-256 is resolved through locations of the scope's accounts
(`OfflineFiles`, see [Lookups by message hash](#lookups-by-message-hash)),
and the file is opened in the store of that location. So a
message that is in a blocked account and in an open one is copied through
the open one. Whatever is not found so is `notAvailable`, without a reason.

**Same record everywhere.** A record has the same values for a plaintext and
a sealed row and in every store, so switching content encryption or a store
split fetches no text again. `thread` is therefore the opened thread, not
the row's thread key. A row that cannot be opened fails the whole request.

**Limits.** 200 locations and 2 MiB, 100 messages and 32 MiB; the client can
ask for fewer bytes. The store picks the rows by their stored length before
it reads them. `content` opens no file and parses nothing. `raw` opens its
files before the audit entry, so that the entry names exactly what is sent
and a file that retention deletes meanwhile is still sent whole, and then
streams them.

**Turns.** `offlineQueue` (`offline_queue.go`) hands out one slot on the
whole server; eight more users wait in order. A user has one request in it.
The slot lasts 30 seconds, as the deadline of the database work and the write
deadline of the response, and a request waits 60 seconds for it, as long as
two answers can take. At its deadline a slot is free, also when its answer
returns later. A free slot goes to the first in the queue at once, so the
first two in the queue get a turn, and two busy users cannot keep out a third. With more slow devices waiting, a later one can get `429` and
asks again. `TestOfflineQueueDeadline` and `TestOfflineQueueThird` run this
on a test clock. A single text too large for a slow line cannot be split: the
client leaves it out and asks again later (`docs/reference/api.md`, "Slow
lines"). The queue is per
process; there is one `serve`.

**Cut answers.** An answer that misses its deadline, or whose file cannot be
read to its end, ends with its connection, never with a last record.

**Audit.** `device.sync_batch` is written before the first byte and fails
closed; it names what the answer holds, also when the connection breaks. It
has no target, since a batch can span accounts (`account_ids`).
`GET /api/audit` leaves out the list of hashes (`withoutHashes`).

## Tags and notes

Each user's own tags and note on a message (#269): the table
`message_annotations` (migration `00061_message_annotations`) and
`internal/store/annotations.go`, the sealed form in `annotations_seal.go`,
the routes in `internal/web/annotations.go`. No page of the web UI shows them.

**One entry per user and message**, by hash, with the tags, the note or
both; an entry that loses the last of them is deleted. Every function takes
the user's ID and returns only their entries, whoever asks. The table is
named in few files, and `TestAnnotationsOnlyHere` fails for a new one: the
entries are in no export, attestation or search.

**Visible or gone.** An entry is served and changed only while its user
sees the message through `ViewerScope`. Nothing in the mail tables points
to an entry or fires for one, so no deletion, retention run, purge or hold
waits for one or fails on one. `Server.housekeep` deletes the entries
whose message their user no longer sees, whatever the cause
(`SweepAnnotations`), and logs how many.

**One snapshot.** `visibleSnapshot` is the only way to that answer, for a
read, a change and the sweep. It reads the scope and the locations in one
`REPEATABLE READ` snapshot: read apart, an account whose envelopes are
sealed in between would hide the mail a user sees by address, and the sweep
would delete notes on it. It never answers with too little: when the scope
cannot be computed, or a live content key is not open in this process after
one try to load it, it fails. The sweep then skips that user and goes on.

**Conflict rule** (`AnnotationChange.apply`). A change says which tags come
on and off, and gives a note with the version it was edited from. For a
tag, the change that arrives last counts. A note is written only if its
version is still the present one, or if the text is the same anyway;
otherwise the answer is `conflict` with the present entry, and the client
joins the two texts. Versions are random, so none comes back after a
deletion or a restore. The entry has one version, its note another: a new
tag is no conflict for a note.

**Routes.** `GET` and `POST /api/annotations` have an access level of their
own, `accessAnnotate`: an API key or a device with the scope `annotate`, and
no session, also not an admin's or an auditor's. An unknown message and one
the user does not see get the same answer. A damaged entry is logged with the
user's ID and the hash. The client's part of the conflict rule is in
`docs/reference/api.md` ("Tags and notes"), and `noteDevice`
(`internal/web/annotations_devices_test.go`) is a client that follows it: two
of them run every order of changes, lost answers and later edits over HTTP.

**Rates**, per user over all devices and keys, in the memory of `serve`: 60
write requests a minute, counted before the body is read, and 50,000 changed
messages a day. The second counts after the work (`auth.Rate.Blocked`, then
`Add`), and only changes with an effect, so the request that reaches the limit
is still finished whole. One write request of a user is decoded, done and
answered at a time (`annotationTurns`); its body is read before, so a slow
line keeps no other device waiting while it sends, and the answer is cut off
after 30 seconds (`annotationAnswerTime`). The list of changes is decoded only up to the first one
too many (`annotationChangeList`).

**Audit.** A request that changed something writes one `annotation.change` in
its transaction: the route makes the entry, the store adds counts and hashes
(`annotationEffect`), never a tag, a text or a length. `GET /api/audit` leaves
out the list (`withoutHashes`).

**Limits**: 32 tags of 64 characters and a note of 16 KiB per message, and
50,000 messages and 32 MiB per user, counted in plaintext bytes (`size`).
They are applied part by part, tags one by one and then the note: what a
limit refuses is named in the result and holds up nothing else, and what
makes an entry smaller always passes. A request has at most 100 changes and
is one transaction.

**Sealed with the first content key.** An entry belongs to a message, not
to an account, so it does not follow an account's switch: while the archive
has a live content key, every entry is sealed (`crypt_version` 1, `sealed`:
the record tags, note), and without one every entry is in plaintext. The
transaction that changes the keys converts the entries
(`convertAnnotations`, 500 at a time), so no entry is ever in plaintext
beside a live key:

- **First key** (an account's switch on, a group's encryption default on,
  `EnsureContentKey`): `newContentKey` seals every entry.
- **`encryption rekey`:** it seals every entry under the new key. One that
  does not open stays as it is, and its key stays live
  (`AnnotationKeyInUse`).
- **`encryption disable`:** `retireContentKeysUnused` opens every entry
  before it retires the keys. One that does not open stops it, with an
  `AnnotationDamagedError` that names the user's ID and the hash, as without
  the key it never would open again; nothing has changed then. `verify`
  lists all of them. The ways out are a restore of `message_annotations`
  from a backup or the deletion of the row in SQL.

A conversion keeps version and time. A read names damaged entries
(`AnnotationSet.Unreadable`), and a change of one gets `unreadable`.

*Refusals first, the key last.* Everything that can refuse a switch, a
default, a rekey or a disable comes before the conversion. The web server
asks `ContentSwitchAllowed` first, without a lock, so a refused member
waits for none. A permitted request pays once: a switch on or a default on
waits for the one place in the process (`ContentKeyPlace`, without a
database connection, given up with the request) and then runs to its end
even when its caller has gone (`inKeyPlace`); the next one finds the key.
Only the stop of the server ends it early, and undoes it whole.

*The lock on the table.* The key's transaction takes `message_annotations`
in `SHARE ROW EXCLUSIVE` mode, which keeps writers out and lets readers,
`pg_dump` included, go on. The first statement of a change is
`LOCK TABLE … IN ROW EXCLUSIVE MODE NOWAIT`, and only then, in a statement
of its own, it reads the live key: either the key's transaction waits for
the change and converts it too, or the change gets `ErrAnnotationsLocked`
at once. If the live key is not open in this process, it is loaded, and if
that fails the change fails; it never writes plaintext instead. The sweep
and `DeleteUser` take the same lock first, but wait for it.

*Order:* the blob lock and the attestation fence, then `content_keys`, then
this table, then accounts, groups and users, then the entries. `DeleteUser`
takes the table before any user's row because a switch on that separates an
account locks the owner's row after it, and the removal of an admin locks
every admin's row.

*Cost.* On a shared machine with one CPU and 1 GB for PostgreSQL, entries
of about 200 bytes, the first key took 1.4 s for 50,000 entries and 37 s
for 500,000; a rekey took as long and a disable a little longer (49 s). The
table grows by about its own size with each conversion until it is
vacuumed, and up to three times that size goes to the WAL.

**Locks.** After the table (above), a change and each batch of the sweep
take the user's row (`KeyShareUser`, `FOR KEY SHARE`, their only `users`
row), then the entries by hash (`FOR UPDATE`). `DeleteUser` holds the
user's row and then deletes the entries through the foreign key; without
the row first, an insert would ask for it while it holds an entry, and the
two would deadlock. Between the two, a change tries the user's turn
(advisory lock class `0x6d6b`, key: the user ID). It never waits for it: a
second change at the same time gets `ErrAnnotationsBusy`, so the totals
hold and a user's requests do not pile up on connections. The visibility is
read before, outside this transaction.

**Change log.** Triggers write an entry of kind 4 (`user_id`, `sha256`) to
[the log of offline copies](#offline-copies-the-change-log) for a new, a
changed and a deleted entry, but not for a change of its form, which keeps
the version, and not when the user is removed.

**Feed.** A location in the walk and the feed has the entry's version as
`annotation`, `null` without an entry, for a device with the scope
`annotate`. The content is not in it. For any other device the store does
not read these log entries, and the field is missing. `annotationEntries`
reads the user's log entries and finds the locations of their messages in
the accounts of the offline scope (`OfflineHashLocations`). An entry on a
message that is in none of them, because the user sees it through a share or
by address or its account must not be copied, is skipped but counts for the
limit of 100,000. There are no
markers for deletions: the log entry says "look again", and the value is then
`null`.

## Start-up of serve and worker

`serve` and `worker` run `prepareInstance` (`cmd/archivum/startup.go`,
#396) before they open their own store. The steps are numbered as in the
plan of #396:

| # | Step | serve | worker | other commands |
|---|---|---|---|---|
| 0 | Load the configuration; the secret key from `ARCHIVUM_SECRET_KEY_FILE` or `ARCHIVUM_SECRET_KEY` (`config.LoadSecretKey`). A refused key configuration is a `config.SecretKeyError` (exit 4). `serve` refuses without a key here, before it listens or migrates. | yes | yes | yes |
| 1 | Listen, and answer with the starting handler (`web.Starting`): `/healthz` 503 `{"status":"starting"}`, everything else 503 with `Retry-After`, behind `protect`. | yes | no | no |
| 2 | Open a short-lived store with `ForMigrations` and take the migration command lock (`LockMigrations`), logging once if it has to wait. | yes | yes | no |
| 3 | With `ARCHIVUM_MIGRATE_ON_START=on`: refuse a migration whose failure is recorded with the same file (exit 3), log the pending migrations and the last `data.backup` audit entry (a warning when none is younger than 26 h), then run `applyMigrations`, the sequence `migrate` runs too (index rebuild, audit partitions, `Store.Migrate`, password upgrade). | yes | yes | `migrate` only, without the record check |
| 4 | Schema check (`Store.SchemaState`): refuse when migrations are pending or the database has a newer migration than the binary (exit 4). | yes | yes | yes, in `openApp`; `backup` and `status` only warn |
| 3b | Encryption at setup (`encryptionAtSetup`, `archive.EnableAtSetup`), on a current schema: on a new instance (`Store.FreshInstance`: setup not complete, no user, no message, no `blob_encryption` row) it runs `encryption enable` on the empty archive, creating a keyring with a slot for the archive key when there is no keyring file. It takes the writers lock and the blob lock exclusively without waiting, as `enable` does, so a command-line writer (an import before the first user) makes it refuse with exit 4 and the holder; under those locks it checks again that the instance is new. Every writer of this version takes the writers lock only at step 8, so it starts with state `on`. Without an archive key it refuses (exit 4), unless `ARCHIVUM_ENCRYPTION_AT_SETUP=off` (test instances). | yes | yes | no |
| 5 | Secret key (`checkSecretKey`): refuse another key than the one whose check value `instance_state.secret_key_check` holds (HMAC-SHA256 with the key over `mail-archive secret key check v1`, `crypto.KeyCheck`), exit 4 with both fingerprints. Without a check value, the key must open one of up to 5 sealed account passwords and 5 TOTP secrets if there are any; then the value is recorded. `secret-key accept` replaces it. | yes | no | no |
| 5b | Identity of the database (`Store.CheckOfflineIdentity`): when the offline feed was written in another cluster or database (a dump loaded by hand), set a new epoch, so that every device syncs its offline copy again (see [Offline copies: the change log](#offline-copies-the-change-log)). | yes | no | no |
| 6 | The start-up checks of encryption at rest (`archive.OpenAtRest`), when the process opens its store after step 8. | yes | yes | writers and readers of message files |
| 7 | Setup token (`recordSetupToken`): while setup is not complete, store the SHA-256 of the configured token (`ARCHIVUM_SETUP_TOKEN_FILE`, loaded at step 0 by `config.SetupTokenFromEnv`, a `config.SetupTokenError` is exit 4) with the time of the first start with it, or clear a stored one when none is configured. | yes | no | no |
| 8 | Release the lock, close the store, then `openApp` and the process's own start; `serve` swaps the handler of its HTTP server to `web.Server`'s (`web.Swap`). | yes | yes | – |

`serve` has one `http.Server` and one listener for its whole run
(`runServe`, `web.Serve`): its handler is a `web.Swap`, an
`atomic.Pointer` that holds the starting handler first and the app after
step 8. No listener or connection is closed by the swap; a request that
began before it ends with the handler it began with.

Child processes get an environment built by `config.ChildEnv`: only the
variables of an allowlist (`pgToolEnvNames` for `pg_dump` and `pg_restore`,
`containerCheckEnvNames` for `prepare-data --check`) and what the caller
adds (the libpq variables of the database connection, the data
directory). An `ARCHIVUM_*`, `KEEPIA_ARCHIVE_*` or `MAIL_ARCHIVE_*` (the old
names) or `PG*`
variable of the process is never passed on. For `pg_dump` and `pg_restore`, `pgToolConn` (`pgtools.go`,
#540) builds those variables and a keyword/value string from one map: host,
port, user, database and password from the app's `pgconn.ParseConfig`, the
TLS and authentication keys from the connection string only, every one
named with the value pgx takes where the string leaves it out (with the
`sslmode` pgx derives for `sslnegotiation=direct` and `sslrootcert=system`),
and always `PGGSSENCMODE=disable`. It refuses
TLS `PG*` variables the string does not override, services and
`sslpassword`, and parses the string with `pgconn.ParseConfig` to compare
its ordered connection attempts with the app's; any difference refuses.

Steps 3 to 7 (but 6) run under the lock, so starts and `migrate` at the
same time apply each migration once: the first runs them, the others wait
and find nothing left; so with encryption at setup and the setup token.
goose's own lock stays nested inside, as for `migrate`.

The setup link (`POST /api/setup`, `internal/web/setup.go`) creates the
first admin in one transaction (`Store.CompleteSetup`): it locks the row of
`instance_state` (`SELECT … FOR UPDATE`), requires that setup is not
complete, that no user exists and that the SHA-256 of the token matches
(`crypto/subtle`) within 7 days of `setup_token_since`, creates the admin,
and sets `setup_completed_at` and `setup_user_id` and clears the token. Every
other creation of a user (`createUser`) locks the same row first and
completes the setup with the first user, so the two are serialized. Wrong
or expired tokens count as failed logins of the address
(`Limiter.BeginAddr`); the token is checked before the password is hashed.
`GET /api/session` without a session reports `setup`: `cli`, `token`,
`expired` or `complete`. The web UI reads the token from the URL fragment
(`web/src/setupLink.ts`), removes it with `history.replaceState` and sends
it in the request body.

goose runs each migration in a transaction of its own and stops at the
first failure; `Store.Migrate` turns its `PartialError` into
`MigrationFailed` with the failed file, its SHA-256 and the migrations of
the run that stayed applied. `TestMigrationsAreTransactional` refuses
`-- +goose NO TRANSACTION`, so a failure always rolls back completely. A
failure whose SQLSTATE class repeats on the same SQL and data (22, 23, 42,
0A, P0) is written to `instance_state` (migration 00039) in a separate
statement, keyed on the version and the file's SHA-256; others (timeouts,
lock and serialization failures, lost connections, cancels) are not, so
the next start retries them. Before `instance_state` exists, nothing is
read or written. A successful `applyMigrations` clears the record.
`Store.InstanceStatus` reports the binary and schema versions, the pending
migrations, the record, the setup state with its times and the state of
encryption at rest (numbers, enums and times only, no error texts); the
caller adds whether `ARCHIVUM_ENCRYPTION_AT_SETUP=off` is configured.

Exit codes come from `codedError` in `main`: `3` for a failed migration
(also `migrate`), `4` for a refused start-up check (also any command that
uses the database while its schema does not match).

## Web server

The server embeds the built UI and serves the JSON API. A middleware checks
the `Host` header and, for state-changing requests, the `Origin` and the
content type; see [Security](../reference/security.md). The UI keeps its state
in the URL and talks only to the API.
