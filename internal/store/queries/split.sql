-- The storage split, the choice for waiting groups and the separation
-- (#35, part 3; migration 00049, internal/store/split.go).

-- name: SplitState :one
SELECT started_at, finished_at, rows_total, bytes_total, rows_examined, copies, bytes_written, skipped, deferred
FROM store_split_state;

-- name: StartSplitState :exec
-- A new walk: the rows of retired stores and their bytes, the walk's
-- counters at 0. A run that has not finished (./archivum storage split restarts
-- it) keeps its start, its copies and their bytes; a new run starts them
-- afresh.
UPDATE store_split_state SET
    started_at = CASE WHEN finished_at IS NULL AND started_at IS NOT NULL THEN started_at ELSE now() END,
    finished_at = NULL,
    rows_total = t.n, bytes_total = t.bytes,
    rows_examined = 0, skipped = 0, deferred = 0,
    copies = CASE WHEN finished_at IS NULL THEN copies ELSE 0 END,
    bytes_written = CASE WHEN finished_at IS NULL THEN bytes_written ELSE 0 END
FROM (SELECT count(*)::bigint AS n, coalesce(sum(m.size), 0)::bigint AS bytes
      FROM messages m
      WHERE m.store_id IN (SELECT s.id FROM message_stores s WHERE s.retired_at IS NOT NULL)) t;

-- name: ResetSplitGroups :exec
-- The per-group figures of a finished run; those of a run that has not
-- finished stay with it.
DELETE FROM store_split_groups
WHERE EXISTS (SELECT 1 FROM store_split_state WHERE finished_at IS NOT NULL);

-- name: CountSplitCopy :exec
-- One copy of the split, in the copy's transaction.
WITH st AS (
    UPDATE store_split_state SET copies = copies + 1, bytes_written = bytes_written + @bytes::bigint
)
INSERT INTO store_split_groups (group_id, copies, bytes) VALUES (@group_id::bigint, 1, @bytes::bigint)
ON CONFLICT (group_id) DO UPDATE SET copies = store_split_groups.copies + 1, bytes = store_split_groups.bytes + EXCLUDED.bytes;

-- name: SplitGroups :many
-- The copies of the current run per group, with whether the group still
-- exists.
SELECT g.group_id, g.copies, g.bytes, (c.id IS NOT NULL)::boolean AS group_exists
FROM store_split_groups g
LEFT JOIN customer_groups c ON c.id = g.group_id
ORDER BY g.group_id;

-- name: StoreGroup :one
-- The customer group a store belongs to: its group, or its account's
-- owner's group; 0 for none.
SELECT coalesce(s.group_id, u.group_id, 0)::bigint
FROM message_stores s
LEFT JOIN accounts a ON a.id = s.account_id
LEFT JOIN users u ON u.id = a.owner_id
WHERE s.id = @id;

-- name: AddSplitState :exec
UPDATE store_split_state SET
    rows_examined = rows_examined + @examined::bigint, copies = copies + @copies::bigint,
    bytes_written = bytes_written + @bytes::bigint, skipped = skipped + @skipped::bigint,
    deferred = deferred + @deferred::bigint;

-- name: FinishSplitState :exec
UPDATE store_split_state SET finished_at = now();

-- name: SplitRows :many
-- One batch of the rows of retired stores, by seq after the cursor, with
-- the number of stores that hold each: one probe of store_holdings_row_idx
-- per row.
SELECT m.seq, m.store_id, m.sha256::text AS sha256, m.size,
       (SELECT count(*) FROM store_holdings h WHERE h.row_store_id = m.store_id AND h.sha256 = m.sha256)::int AS holders
FROM messages m
WHERE m.store_id IN (SELECT s.id FROM message_stores s WHERE s.retired_at IS NOT NULL)
  AND m.seq > @after_seq::bigint
ORDER BY m.seq
LIMIT @row_limit;

-- name: SplitPending :one
-- Whether a row of a retired store has more than one holding: the split has work. It stops
-- at the first such row.
SELECT EXISTS (
    SELECT 1 FROM store_holdings a
    JOIN message_stores r ON r.id = a.row_store_id AND r.retired_at IS NOT NULL
    JOIN store_holdings b ON b.row_store_id = a.row_store_id AND b.sha256 = a.sha256 AND b.store_id > a.store_id)::boolean;

-- name: StoreSharesRetired :one
-- Whether a store holds a row of a retired store that another store holds
-- too: the split has work for it.
SELECT EXISTS (
    SELECT 1 FROM store_holdings h
    JOIN message_stores r ON r.id = h.row_store_id AND r.retired_at IS NOT NULL
    WHERE h.store_id = @store_id
      AND EXISTS (SELECT 1 FROM store_holdings o
                  WHERE o.row_store_id = h.row_store_id AND o.sha256 = h.sha256 AND o.store_id <> h.store_id))::boolean;

-- name: LockSplitRow :one
-- The row FOR UPDATE: a save that reuses it through a holding (the
-- location trigger's FOR SHARE), a switch (FOR NO KEY UPDATE) and another
-- job wait until the transaction ends.
SELECT seq, size, has_attachment FROM messages
WHERE store_id = @store_id AND sha256 = @sha256::bpchar
FOR UPDATE;

-- name: LockQueuedOCRJobs :exec
-- The row's queued attachment_ocr jobs FOR UPDATE, before
-- SplitRowDeferred: a pool's claim (SKIP LOCKED) passes over them until
-- the row's transaction ends, so a job is either claimed before (running:
-- the row is deferred) or after, under the key a move gave it.
SELECT j.id FROM jobs j
WHERE j.message_sha256 = @sha256::bpchar AND j.store_id = @store_id
  AND j.kind = 'attachment_ocr' AND j.state = 'queued'
FOR UPDATE;

-- name: SplitRowDeferred :one
-- Whether the row waits for something else: a pending candidate of an
-- open deletion run, or a queued or running message job. A queued
-- attachment_ocr job does not hold the row (pklnx/archivum#163): such
-- jobs can wait for days behind the OCR backlog, or for good with OCR
-- off; a move re-keys it, a copy gets its own (queueMovedOCR).
SELECT (EXISTS (SELECT 1 FROM deletion_candidates c
                WHERE c.run_id IN (SELECT r.id FROM deletion_runs r WHERE r.state IN ('proposed', 'confirmed'))
                  AND c.message_sha256 = @sha256::bpchar AND c.store_id = @store_id AND c.state = 'pending')
        OR EXISTS (SELECT 1 FROM jobs j
                   WHERE j.message_sha256 = @sha256::bpchar AND j.store_id = @store_id
                     AND j.state IN ('queued', 'running')
                     AND NOT (j.kind = 'attachment_ocr' AND j.state = 'queued')))::boolean;

-- name: LockRowHolders :many
-- The locations on a row, FOR UPDATE, by id, with the store of each
-- location's account (its holder; the row's own store for own ones).
SELECT l.id, a.store_id AS holder
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
WHERE l.store_id = @store_id AND l.message_sha256 = @sha256::bpchar
ORDER BY l.id
FOR UPDATE OF l;

-- name: RowHolders :many
-- The stores whose accounts have locations on a row, by their lowest
-- location id (the first is the keeper), without a lock: for the files to
-- write before the row's transaction.
SELECT a.store_id AS holder
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
WHERE l.store_id = @store_id AND l.message_sha256 = @sha256::bpchar
GROUP BY a.store_id
ORDER BY min(l.id);

-- name: InsertSplitCopy :execrows
-- The copy of a row for store to_store: the same content, index fields,
-- thread and created_at, the copy's own file, a new seq, and
-- split_from_seq: the seq of the row the content was first archived as
-- (its leaf in the attestation chain, its archive_seq in a GoBD export).
INSERT INTO messages (store_id, sha256, size, message_id, subject, from_addr, sent_at, stored_path, created_at,
                      body_text, to_addr, cc_addr, attachment_names, has_attachment, index_version,
                      in_reply_to, reference_ids, thread_id, split_from_seq)
SELECT @to_store::bigint, m.sha256, m.size, m.message_id, m.subject, m.from_addr, m.sent_at, @stored_path::text, m.created_at,
       m.body_text, m.to_addr, m.cc_addr, m.attachment_names, m.has_attachment, m.index_version,
       m.in_reply_to, m.reference_ids, m.thread_id, coalesce(m.split_from_seq, m.seq)
FROM messages m
WHERE m.store_id = @from_store::bigint AND m.sha256 = @sha256::bpchar
ON CONFLICT (sha256, store_id) DO NOTHING;

-- name: CopyAttachmentTexts :exec
INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text, ocr_version)
SELECT @to_store::bigint, t.message_sha256, t.part_index, t.filename, t.status, t.body_text, t.ocr_version
FROM attachment_texts t
WHERE t.store_id = @from_store::bigint AND t.message_sha256 = @sha256::bpchar
ON CONFLICT DO NOTHING;

-- name: CopyAttachmentState :execrows
INSERT INTO attachment_index_state (store_id, message_sha256, version)
SELECT @to_store::bigint, s.message_sha256, s.version
FROM attachment_index_state s
WHERE s.store_id = @from_store::bigint AND s.message_sha256 = @sha256::bpchar
ON CONFLICT DO NOTHING;

-- name: MoveHolderLocations :execrows
-- The locations of store to_store's accounts on a row move to the copy
-- of to_store; id, folder, UID, flags, dates and attachment_text_ok stay.
-- The location trigger releases to_store's holding as they move.
UPDATE message_locations l SET store_id = @to_store::bigint
FROM folders f, accounts a
WHERE f.id = l.folder_id AND a.id = f.account_id AND a.store_id = @to_store::bigint
  AND l.store_id = @from_store::bigint AND l.message_sha256 = @sha256::bpchar;

-- name: MoveRowToStore :execrows
-- A separation's move: the row of a group store goes to the account's
-- store, with its own file. The composite foreign keys cascade to the
-- locations, attachment text, extraction state and jobs; seq and hash stay.
UPDATE messages SET store_id = @to_store::bigint, stored_path = @stored_path::text
WHERE store_id = @from_store::bigint AND sha256 = @sha256::bpchar;

-- name: RekeyMessageJobs :exec
-- The message jobs of a moved row name their copy (message_job_key).
UPDATE jobs SET key = message_job_key(store_id, message_sha256)
WHERE store_id = @to_store::bigint AND message_sha256 = @sha256::bpchar
  AND key = message_job_key(@from_store::bigint, @sha256::bpchar);

-- name: StoreSwitch :one
-- The store switch of migration 00049: the account's new store, 0 when it
-- already writes into its own.
SELECT coalesce(store_switch(@account_id::bigint), 0)::bigint;

-- name: AccountStoreInfo :one
SELECT a.id, a.name, a.store_id, a.owner_id, s.group_id AS store_group, s.account_id AS store_account,
       u.group_id AS owner_group
FROM accounts a
JOIN message_stores s ON s.id = a.store_id
LEFT JOIN users u ON u.id = a.owner_id
WHERE a.id = @id;

-- name: InsertSeparation :one
INSERT INTO store_separations (account_id, group_id, from_store, to_store, reason)
VALUES (@account_id, @group_id, @from_store, @to_store, @reason)
RETURNING id;

-- name: SeparationOf :one
SELECT * FROM store_separations WHERE to_store = @to_store;

-- name: AddSeparation :exec
UPDATE store_separations SET
    rows_examined = rows_examined + @examined::bigint, moves = moves + @moves::bigint,
    copies = copies + @copies::bigint, skipped = skipped + @skipped::bigint
WHERE id = @id;

-- name: FinishSeparation :execrows
UPDATE store_separations SET finished_at = now() WHERE id = @id AND finished_at IS NULL;

-- name: OpenSeparations :many
-- The separations still running, with the account's, its owner's and the
-- group's name.
SELECT p.id, p.account_id, p.from_store, p.to_store, coalesce(a.name, '')::text AS account, p.group_id, coalesce(g.name, '')::text AS group_name,
       coalesce(u.name, '')::text AS owner, p.reason, p.started_at, p.rows_examined, p.moves, p.copies, p.skipped
FROM store_separations p
LEFT JOIN accounts a ON a.id = p.account_id
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN customer_groups g ON g.id = p.group_id
WHERE p.finished_at IS NULL
ORDER BY p.id;

-- name: SeparationHoldings :many
-- One batch of a store's holdings by hash after the cursor, with whether
-- the row's store is retired.
SELECT h.sha256::text AS sha256, h.row_store_id, (r.retired_at IS NOT NULL)::boolean AS retired
FROM store_holdings h
JOIN message_stores r ON r.id = h.row_store_id
WHERE h.store_id = @store_id AND h.sha256 > @after_sha::bpchar
ORDER BY h.sha256
LIMIT @row_limit;

-- name: StoreShares :one
-- Whether a store still shares a row with another store: a holding of a
-- row of an active store, or of a row another store holds too
-- (account_move_blocker's 'split').
SELECT EXISTS (
    SELECT 1 FROM store_holdings h
    JOIN message_stores r ON r.id = h.row_store_id
    WHERE h.store_id = @store_id
      AND (r.retired_at IS NULL
           OR EXISTS (SELECT 1 FROM store_holdings o
                      WHERE o.row_store_id = h.row_store_id AND o.sha256 = h.sha256 AND o.store_id <> h.store_id)))::boolean;

-- name: ChooseWaitingGroup :one
-- The choice for a waiting group: set and fixed in one statement, only
-- while it waits. It conflicts with the entries' locks (the fixing UPDATE
-- and FOR SHARE, customer_group_entry), so an entry and a choice are
-- serialized.
UPDATE customer_groups SET deduplicate = @deduplicate::boolean, deduplicate_fixed_at = now()
WHERE id = @id AND deduplicate IS NULL
RETURNING *;

-- name: GroupStoreOf :one
SELECT id, retired_at FROM message_stores WHERE group_id = @group_id;

-- name: AccountsOnStore :many
SELECT id FROM accounts WHERE store_id = @store_id ORDER BY id;

-- name: RetireStore :execrows
-- A group store is retired once no account writes into it.
UPDATE message_stores s SET retired_at = now()
WHERE s.id = @store_id::bigint AND s.retired_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM accounts a WHERE a.store_id = @store_id::bigint);

-- name: ChoiceEstimate :one
-- What a "not allowed" choice adds: the accounts on the group's store, the
-- rows several of them hold (rows of the group store and rows it holds),
-- and the copies and bytes the split then writes: per row, the number of
-- those accounts minus one.
WITH held AS (
    SELECT l.store_id, l.message_sha256, count(DISTINCT a.id) AS accounts
    FROM accounts a
    JOIN folders f ON f.account_id = a.id
    JOIN message_locations l ON l.folder_id = f.id
    WHERE a.store_id = @store_id::bigint
    GROUP BY l.store_id, l.message_sha256
)
SELECT (SELECT count(*) FROM accounts WHERE store_id = @store_id::bigint)::bigint AS accounts,
       count(*) FILTER (WHERE h.accounts > 1)::bigint AS messages,
       coalesce(sum(h.accounts - 1), 0)::bigint AS copies,
       coalesce(sum((h.accounts - 1) * m.size), 0)::bigint AS bytes
FROM held h
JOIN messages m ON m.store_id = h.store_id AND m.sha256 = h.message_sha256;

-- name: WaitingGroups :many
-- The groups that wait for their deduplication choice.
SELECT id, name FROM customer_groups WHERE deduplicate IS NULL ORDER BY lower(name), id;

-- name: MessageStoreRetired :one
SELECT (retired_at IS NOT NULL)::boolean AS retired FROM message_stores WHERE id = @id;

-- name: StoreJobsActive :one
-- Whether the split or a separation is queued or running.
SELECT EXISTS (SELECT 1 FROM jobs WHERE kind IN ('store_split', 'store_separate') AND state IN ('queued', 'running'))::boolean;

-- name: RestartQueuedJob :execrows
-- ./archivum storage split: a queued split or separation job (one that waits
-- for a retry, or between two passes) starts afresh at once, with the
-- caller's payload (no cursor) and its attempts reset. A running, done or
-- failed job is left to EnqueueJob.
UPDATE jobs SET payload = @payload::jsonb, attempts = 0, run_after = now(), last_error = NULL
WHERE kind = @kind AND key = @key AND state = 'queued';
