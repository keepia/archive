-- name: InsertDeletionRun :one
INSERT INTO deletion_runs (created_by) VALUES (sqlc.narg(created_by)) RETURNING id, created_at;

-- name: InsertDeletionCandidates :execrows
-- Every copy of a message (#35) whose locations all have an ended
-- retention period and no hold. A location without a rule ends at
-- 'infinity', so it keeps the copy (bool_and would ignore a NULL).
--
-- The hold rule of every deletion, here and in DeletableOf, PurgeHolds,
-- PurgeHeldOf and SkipRearchive: a hold keeps all mail of its user,
-- account, group and period. No hash is passed, so its search filter
-- counts as met: search can miss a message, and that must never delete it.
-- The period gets a day at each end, because zone names in a Date header
-- are read as UTC, and a message without a readable Date is inside. The
-- database trigger (message_locations_retention_guard) still checks the
-- stored matches, a subset of this rule. Reads (search.sql, gobd.sql)
-- follow the matches.
INSERT INTO deletion_candidates (run_id, store_id, message_sha256, size, retain_until)
SELECT @run_id::bigint, l.store_id, l.message_sha256, max(m.size),
       max(location_retain_until(l.folder_id, m.sent_at, l.internal_date, m.created_at))::timestamptz
FROM message_locations l
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
GROUP BY l.message_sha256, l.store_id
HAVING bool_and(location_retain_until(l.folder_id, m.sent_at, l.internal_date, m.created_at) <= now())
   AND NOT bool_or(location_held(NULL, l.folder_id,
                                  CASE WHEN m.sent_at IS NOT NULL THEN GREATEST(m.sent_at, l.internal_date) + interval '1 day' END,
                                  CASE WHEN m.sent_at IS NOT NULL THEN LEAST(m.sent_at, l.internal_date) - interval '1 day' END));

-- name: SetDeletionRunCounts :one
-- The preview's figures are per message, as before message stores (#35):
-- two copies of one message in two stores count once, with the size of
-- one. The run deletes each copy on its own.
UPDATE deletion_runs r
SET candidates = (SELECT count(DISTINCT c.message_sha256) FROM deletion_candidates c WHERE c.run_id = @id::bigint),
    bytes = (SELECT coalesce(sum(h.size), 0)
             FROM (SELECT max(c.size) AS size FROM deletion_candidates c
                   WHERE c.run_id = @id::bigint GROUP BY c.message_sha256) h)::bigint
WHERE r.id = @id::bigint
RETURNING r.candidates, r.bytes;

-- name: GetDeletionRun :one
SELECT r.id, r.state, r.created_at, cu.name AS created_by, r.candidates, r.bytes, r.confirmed_at,
       fu.name AS confirmed_by, r.finished_at, r.deleted, r.kept
FROM deletion_runs r
LEFT JOIN users cu ON cu.id = r.created_by
LEFT JOIN users fu ON fu.id = r.confirmed_by
WHERE r.id = @id;

-- name: ListDeletionRuns :many
SELECT r.id, r.state, r.created_at, cu.name AS created_by, r.candidates, r.bytes, r.confirmed_at,
       fu.name AS confirmed_by, r.finished_at, r.deleted, r.kept
FROM deletion_runs r
LEFT JOIN users cu ON cu.id = r.created_by
LEFT JOIN users fu ON fu.id = r.confirmed_by
ORDER BY r.id DESC
LIMIT @row_limit;

-- name: OpenDeletionRunID :one
SELECT id FROM deletion_runs WHERE state IN ('proposed', 'confirmed');

-- name: ConfirmDeletionRun :execrows
UPDATE deletion_runs SET state = 'confirmed', confirmed_at = now(), confirmed_by = sqlc.narg(confirmed_by)
WHERE id = @id AND state = 'proposed';

-- name: CancelDeletionRun :execrows
UPDATE deletion_runs SET state = 'cancelled', finished_at = now()
WHERE id = @id AND state = 'proposed';

-- name: FinishDeletionRun :execrows
UPDATE deletion_runs SET state = 'done', finished_at = now()
WHERE id = @id AND state = 'confirmed';

-- name: AddDeletionRunCounts :exec
UPDATE deletion_runs SET deleted = deleted + @deleted::int, kept = kept + @kept::int WHERE id = @id;

-- name: PendingCandidates :many
-- After the whole key, so that two copies of a hash are both returned (#35).
SELECT message_sha256::text AS sha256, store_id FROM deletion_candidates
WHERE run_id = @run_id AND state = 'pending' AND (message_sha256, store_id) > (@after::bpchar, @after_store::bigint)
ORDER BY message_sha256, store_id
LIMIT @row_limit;

-- name: DeletableOf :many
-- The candidate check again, restricted to some messages, at deletion
-- time: a rule removed, a hold added or a new location since the preview
-- keeps the copy. Per copy (#35): a copy's own locations decide.
SELECT l.message_sha256::text AS sha256, l.store_id
FROM message_locations l
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = l.store_id AND k.sha = l.message_sha256
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
GROUP BY l.message_sha256, l.store_id
HAVING bool_and(location_retain_until(l.folder_id, m.sent_at, l.internal_date, m.created_at) <= now())
   AND NOT bool_or(location_held(NULL, l.folder_id,
                                  CASE WHEN m.sent_at IS NOT NULL THEN GREATEST(m.sent_at, l.internal_date) + interval '1 day' END,
                                  CASE WHEN m.sent_at IS NOT NULL THEN LEAST(m.sent_at, l.internal_date) - interval '1 day' END));

-- name: InsertTombstones :execrows
-- One per copy (#35), with its store.
INSERT INTO deleted_messages (sha256, store_id, size, message_seq, archived_at, retain_until, locations, run_id)
SELECT m.sha256, m.store_id, m.size, m.seq, m.created_at,
       (SELECT max(location_retain_until(l.folder_id, m.sent_at, l.internal_date, m.created_at))
        FROM message_locations l WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id),
       (SELECT count(*) FROM message_locations l WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id),
       @run_id::bigint
FROM messages m
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = m.store_id AND k.sha = m.sha256
ORDER BY m.seq;

-- name: InsertRetentionMarks :execrows
-- The deletion marks of a run's batch (#539), after its tombstones and
-- before its locations go: every account and customer group (0: without
-- an owner) that holds the copy (#35), with the tombstone.
INSERT INTO deletion_marks (sha256, store_id, archived_at, account_ids, group_ids, run_id, tombstone_id)
SELECT d.sha256, d.store_id, d.archived_at,
       ARRAY(SELECT DISTINCT f.account_id
             FROM message_locations l JOIN folders f ON f.id = l.folder_id
             WHERE l.message_sha256 = d.sha256 AND l.store_id = d.store_id ORDER BY 1),
       ARRAY(SELECT DISTINCT coalesce(o.group_id, 0)
             FROM message_locations l
             JOIN folders f ON f.id = l.folder_id
             JOIN accounts a ON a.id = f.account_id
             LEFT JOIN users o ON o.id = a.owner_id
             WHERE l.message_sha256 = d.sha256 AND l.store_id = d.store_id ORDER BY 1),
       d.run_id, d.id
FROM deleted_messages d
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = d.store_id AND k.sha = d.sha256
WHERE d.run_id = @run_id::bigint
ORDER BY d.id;

-- name: InsertRetentionDeletions :execrows
-- The deletion records of the attestation chain (#66), in the same
-- transaction as the tombstones.
INSERT INTO message_deletions (message_seq, sha256, reason)
SELECT m.seq, m.sha256, 'retention' FROM messages m
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = m.store_id AND k.sha = m.sha256
ORDER BY m.seq;

-- name: DeleteLocationsOf :execrows
-- The locations of the copies (#35).
DELETE FROM message_locations l
USING (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE l.store_id = k.store_id AND l.message_sha256 = k.sha;

-- name: DeleteMessagesOf :execrows
DELETE FROM messages m
USING (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE m.store_id = k.store_id AND m.sha256 = k.sha;

-- name: ScheduleBlobRemovals :exec
-- The files of the copies (#35), each in its store.
INSERT INTO blob_removals (store_id, sha256, due_at)
SELECT k.store_id, k.sha, @due_at::timestamptz FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
ON CONFLICT (sha256, store_id) DO UPDATE SET due_at = GREATEST(blob_removals.due_at, EXCLUDED.due_at);

-- name: MarkCandidates :exec
UPDATE deletion_candidates c SET state = @state
FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE c.run_id = @run_id AND c.store_id = k.store_id AND c.message_sha256 = k.sha AND c.state = 'pending';

-- name: DeletionRunSummary :many
-- The pending candidates of a run by owner (with the owner's customer
-- group), account, folder and the year their retention period ended in,
-- for the review. A message found in two folders counts in both. A period ends at 1 January in its rule's zone,
-- which the candidate does not carry; one day after the end is in the next
-- year in UTC for any rule zone west of UTC and up to +24 h east (#406).
SELECT coalesce(u.name, '')::text AS owner, a.name AS account, f.name AS folder,
       (extract(year FROM (c.retain_until + interval '1 day') AT TIME ZONE 'UTC') - 1)::int AS year,
       count(DISTINCT c.message_sha256)::bigint AS messages,
       g.id AS group_id, g.name AS group_name
FROM deletion_candidates c
JOIN message_locations l ON l.message_sha256 = c.message_sha256 AND l.store_id = c.store_id
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN customer_groups g ON g.id = u.group_id
WHERE c.run_id = @run_id AND c.state = 'pending'
GROUP BY 1, 2, 3, 4, g.id, g.name
ORDER BY 1, 2, 3, 4;

-- name: DeletionCandidateDetails :many
-- The candidates of a run with what the CLI shows in the review, one row
-- per message (#35): the copies of a hash in several stores are one row,
-- with the latest end of their periods, the places of all of them, the
-- metadata of the copy in the lowest store, and pending while any copy is
-- (else deleted if any copy was).
SELECT c.message_sha256::text AS sha256, c.size, c.retain_until, c.state,
       m.subject, m.from_addr, m.sent_at,
       -- A sealed row (#22): subject and sender are in sealed_meta, opened
       -- in Go.
       c.first_store::bigint AS first_store, m.crypt_version, m.sealed_meta,
       coalesce((SELECT array_agg(DISTINCT coalesce(u.name, '-') || '/' || a.name || '/' || f.name)
                 FROM deletion_candidates cc
                 JOIN message_locations l ON l.message_sha256 = cc.message_sha256 AND l.store_id = cc.store_id
                 JOIN folders f ON f.id = l.folder_id
                 JOIN accounts a ON a.id = f.account_id
                 LEFT JOIN users u ON u.id = a.owner_id
                 WHERE cc.run_id = @run_id AND cc.message_sha256 = c.message_sha256), '{}')::text[] AS places
FROM (SELECT d.message_sha256, max(d.size)::bigint AS size, max(d.retain_until)::timestamptz AS retain_until,
             (CASE WHEN bool_or(d.state = 'pending') THEN 'pending'
                   WHEN bool_or(d.state = 'deleted') THEN 'deleted' ELSE min(d.state) END)::text AS state,
             min(d.store_id) AS first_store
      FROM deletion_candidates d WHERE d.run_id = @run_id GROUP BY d.message_sha256) c
LEFT JOIN messages m ON m.sha256 = c.message_sha256 AND m.store_id = c.first_store
ORDER BY c.retain_until, c.message_sha256;

-- name: BlobRemovalDue :one
SELECT EXISTS (SELECT 1 FROM blob_removals WHERE due_at <= now());

-- name: DueBlobRemovals :many
-- Due file removals, and whether the copy was archived again into its
-- store (#35). After the whole key, so that two copies of a hash are both
-- returned.
SELECT b.sha256::text AS sha256, b.store_id, b.due_at,
       EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = b.sha256 AND m.store_id = b.store_id) AS archived
FROM blob_removals b
WHERE b.due_at <= now()
  AND (b.due_at, b.sha256, b.store_id) > (@after_due::timestamptz, @after_sha::bpchar, @after_store::bigint)
ORDER BY b.due_at, b.sha256, b.store_id
LIMIT @row_limit;

-- name: DeleteBlobRemovals :execrows
DELETE FROM blob_removals b
USING (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE b.store_id = k.store_id AND b.sha256 = k.sha AND b.due_at <= now();

-- name: DeletionMarksOf :many
-- The hashes of a batch deleted from the account or its customer group
-- (group_id 0: accounts without an owner): a deletion mark names the
-- account or the group, or a tombstone has no mark (written before 1.6.0,
-- or by a process of an older version since; it counts for every group).
-- With the earliest matching archived_at, and whether the copy in the
-- saving store exists now (then the file belongs to that copy; #35). Marks of other
-- accounts and groups do not count, so the answer never depends on what
-- other groups deleted (#539).
WITH hit AS (
    SELECT k.sha256, k.archived_at
    FROM deletion_marks k
    WHERE k.sha256 = ANY (@shas::bpchar[])
      AND (@account_id::bigint = ANY (k.account_ids) OR @group_id::bigint = ANY (k.group_ids))
    UNION ALL
    SELECT d.sha256, d.archived_at
    FROM deleted_messages d
    WHERE d.sha256 = ANY (@shas::bpchar[])
      AND NOT EXISTS (SELECT 1 FROM deletion_marks k WHERE k.tombstone_id = d.id)
)
SELECT h.sha256::text AS sha256, min(h.archived_at)::timestamptz AS archived_at,
       EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = h.sha256 AND m.store_id = @store_id::bigint) AS archived
FROM hit h
GROUP BY h.sha256;

-- name: GroupHasLocations :many
-- The hashes of a batch that an account of the customer group holds, the
-- saving account included (gone locations too); group 0 is the accounts
-- without an owner. Driven from the group's own folders: one probe of
-- message_locations_folder_sha_idx per folder and hash, so the cost
-- depends only on the group's folders and the batch, never on how many
-- accounts of other groups hold the same bytes (#539). The LATERAL
-- subquery's LIMIT 1 is the fence: without it the planner flattens the
-- probes into a lookup of each hash in message_locations_sha_idx, in the
-- custom and in the generic plan (TestGroupHasLocationsPlan). OFFSET 0 on
-- the group's folders is the second fence of the shape GroupHeldMessages
-- uses. Unlike GroupHeldMessages (storage usage), it counts the saving
-- account and group 0 (TestDeletionMarksGroupZero, TestDeletionMarksRetention).
SELECT DISTINCT s.sha::text AS sha256
FROM unnest(@shas::bpchar[]) AS s (sha)
CROSS JOIN (
    SELECT f.id FROM folders f
    JOIN accounts a ON a.id = f.account_id
    LEFT JOIN users o ON o.id = a.owner_id
    WHERE coalesce(o.group_id, 0) = @group_id::bigint
    OFFSET 0
) gf
JOIN LATERAL (
    SELECT 1 FROM message_locations ml
    WHERE ml.folder_id = gf.id AND ml.message_sha256 = s.sha
    LIMIT 1
) held ON true;

-- name: SkipRearchive :one
-- Whether a deleted message would already be expired at a new location:
-- its period, from no later than when it was first archived, has ended
-- and no hold covers it, by the hold rule of InsertDeletionCandidates.
SELECT (location_retain_until(@folder_id::bigint, sqlc.narg(sent_at)::timestamptz,
                              sqlc.narg(internal_date)::timestamptz, @archived_at::timestamptz) <= now()
        AND NOT location_held(NULL, @folder_id::bigint,
                              CASE WHEN sqlc.narg(sent_at)::timestamptz IS NOT NULL THEN GREATEST(sqlc.narg(sent_at)::timestamptz, sqlc.narg(internal_date)::timestamptz) + interval '1 day' END,
                              CASE WHEN sqlc.narg(sent_at)::timestamptz IS NOT NULL THEN LEAST(sqlc.narg(sent_at)::timestamptz, sqlc.narg(internal_date)::timestamptz) - interval '1 day' END))::boolean AS skip;

-- name: IsTombstoned :one
SELECT EXISTS (SELECT 1 FROM deleted_messages WHERE sha256 = @sha256::bpchar);

-- name: DeletionCounts :one
SELECT (SELECT count(*) FROM blob_removals)::bigint AS pending_files,
       coalesce((SELECT id FROM deletion_runs WHERE state IN ('proposed', 'confirmed')), 0)::bigint AS open_run;

-- name: DeletedFiles :many
-- Of some copies (#35), those deleted (retention or account purge), or
-- whose file is scheduled for removal without a deletion (the old file of
-- a row a separation moved, a copy's file the split did not use; #35 part
-- 3), and not archived again into their store, and whether their file is
-- scheduled for removal. A tombstone written before the stores (store_id
-- NULL) is one of store 0.
SELECT k.sha::text AS sha256, k.store_id::bigint AS store_id,
       EXISTS (SELECT 1 FROM blob_removals b WHERE b.sha256 = k.sha AND b.store_id = k.store_id) AS scheduled
FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE (EXISTS (SELECT 1 FROM deleted_messages d WHERE d.sha256 = k.sha AND coalesce(d.store_id, 0) = k.store_id)
       OR EXISTS (SELECT 1 FROM blob_removals b WHERE b.sha256 = k.sha AND b.store_id = k.store_id))
  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = k.sha AND m.store_id = k.store_id);
