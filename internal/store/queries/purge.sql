-- name: PurgeCounts :one
-- What a purge of the account removes: its locations, its messages (the
-- copies its locations are on, #35), and of those the ones without a
-- location in any other account (deleted).
WITH loc AS (
    SELECT l.store_id, l.message_sha256 FROM message_locations l
    JOIN folders f ON f.id = l.folder_id
    WHERE f.account_id = @account_id::bigint
), msgs AS (
    SELECT DISTINCT store_id, message_sha256 FROM loc
), last AS (
    SELECT s.store_id, s.message_sha256 FROM msgs s
    WHERE NOT EXISTS (SELECT 1 FROM message_locations o
                      JOIN folders fo ON fo.id = o.folder_id
                      WHERE o.message_sha256 = s.message_sha256 AND o.store_id = s.store_id
                        AND fo.account_id <> @account_id::bigint)
)
SELECT (SELECT count(*) FROM loc)::bigint AS locations,
       (SELECT count(*) FROM msgs)::bigint AS messages,
       (SELECT count(*) FROM last)::bigint AS deleted,
       (SELECT coalesce(sum(m.size), 0) FROM last
        JOIN messages m ON m.sha256 = last.message_sha256 AND m.store_id = last.store_id)::bigint AS deleted_bytes;

-- name: PurgeKeptIn :many
-- Where the account's messages that a purge keeps are too (on the same
-- copy, #35): counts by owner and account, no message details.
SELECT coalesce(u.name, '')::text AS owner, a.owner_id, a.name AS account, count(DISTINCT o.message_sha256)::bigint AS messages
FROM message_locations o
JOIN folders fo ON fo.id = o.folder_id
JOIN accounts a ON a.id = fo.account_id
LEFT JOIN users u ON u.id = a.owner_id
WHERE a.id <> @account_id::bigint
  AND (o.store_id, o.message_sha256) IN (SELECT l.store_id, l.message_sha256 FROM message_locations l
                                         JOIN folders f ON f.id = l.folder_id
                                         WHERE f.account_id = @account_id::bigint)
GROUP BY 1, 2, 3
ORDER BY 1, 3;

-- name: PurgeKeptOutsideOwner :one
-- The account's messages that a purge keeps only because accounts of
-- other owners (or of none) hold them: they have a location in another
-- account and in no other account of the account's owner, on the same
-- copy (#35).
WITH msgs AS (
    SELECT DISTINCT l.store_id, l.message_sha256 FROM message_locations l
    JOIN folders f ON f.id = l.folder_id
    WHERE f.account_id = @account_id::bigint
)
SELECT count(*)::bigint FROM msgs s
WHERE EXISTS (SELECT 1 FROM message_locations o
              JOIN folders fo ON fo.id = o.folder_id
              WHERE o.message_sha256 = s.message_sha256 AND o.store_id = s.store_id AND fo.account_id <> @account_id::bigint)
  AND NOT EXISTS (SELECT 1 FROM message_locations o
                  JOIN folders fo ON fo.id = o.folder_id
                  JOIN accounts a ON a.id = fo.account_id
                  WHERE o.message_sha256 = s.message_sha256 AND o.store_id = s.store_id AND fo.account_id <> @account_id::bigint
                    AND a.owner_id = (SELECT x.owner_id FROM accounts x WHERE x.id = @account_id::bigint));

-- name: PurgeRules :many
-- Every rule of the account, also for folders it does not have: deleting
-- the account would drop them (ON DELETE CASCADE).
SELECT id, folder, years FROM retention_rules WHERE account_id = @account_id::bigint ORDER BY id;

-- name: PurgeHolds :many
-- The holds that keep the account: every hold naming it, released ones
-- too (their record keeps it), and every active hold covering one of its
-- locations, by the hold rule of InsertDeletionCandidates.
SELECT h.id, h.name, (h.released_at IS NOT NULL)::boolean AS released,
       coalesce(h.account_id = @account_id::bigint, false)::boolean AS names_account
FROM legal_holds h
WHERE h.account_id = @account_id::bigint
   OR h.id IN (SELECT location_holds(NULL, l.folder_id,
                               CASE WHEN m.sent_at IS NOT NULL THEN GREATEST(m.sent_at, l.internal_date) + interval '1 day' END,
                               CASE WHEN m.sent_at IS NOT NULL THEN LEAST(m.sent_at, l.internal_date) - interval '1 day' END)
               FROM message_locations l
               JOIN folders f ON f.id = l.folder_id
               JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
               WHERE f.account_id = @account_id::bigint)
ORDER BY h.id;

-- name: PurgeNamingBlockers :one
-- The blockers a purge re-checks in every batch and at the end: rules of
-- the account and holds naming it.
SELECT (SELECT count(*) FROM retention_rules r WHERE r.account_id = @account_id::bigint)::bigint AS rules,
       (SELECT count(*) FROM legal_holds h WHERE h.account_id = @account_id::bigint)::bigint AS holds;

-- name: InsertAccountPurge :one
INSERT INTO account_purges (account_id, account_name, account_kind, account_version, owner_id, owner_name, expected, created_by)
VALUES (@account_id, @account_name, @account_kind, @account_version, sqlc.narg(owner_id), sqlc.narg(owner_name), @expected,
        sqlc.narg(created_by))
RETURNING id;

-- name: GetAccountPurge :one
SELECT p.id, p.account_id, p.account_name, p.account_kind, p.account_version, p.owner_id, p.owner_name, p.state,
       p.expected, p.created_at, cu.name AS created_by, p.finished_at, p.locations, p.deleted, p.kept, p.note
FROM account_purges p
LEFT JOIN users cu ON cu.id = p.created_by
WHERE p.id = @id;

-- name: LockAccountPurge :one
SELECT id, account_id, account_version, owner_id, state, expected, deleted
FROM account_purges WHERE id = @id FOR UPDATE;

-- name: OpenAccountPurgeID :one
SELECT id FROM account_purges WHERE state = 'confirmed';

-- name: PurgeBatchShas :many
-- The next messages of the account to purge (the copies its locations are
-- on, #35), in key order. Purged ones leave the account, so no cursor is
-- needed.
SELECT DISTINCT l.message_sha256::text AS sha256, l.store_id
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
WHERE f.account_id = @account_id::bigint
ORDER BY 1, 2
LIMIT @row_limit;

-- name: PurgeHeldOf :one
-- Whether an active hold covers one of the account's locations of the
-- copies (#35), by the hold rule of InsertDeletionCandidates.
SELECT coalesce(bool_or(location_held(NULL, l.folder_id,
                                      CASE WHEN m.sent_at IS NOT NULL THEN GREATEST(m.sent_at, l.internal_date) + interval '1 day' END,
                                      CASE WHEN m.sent_at IS NOT NULL THEN LEAST(m.sent_at, l.internal_date) - interval '1 day' END)), false)::boolean AS held
FROM message_locations l
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = l.store_id AND k.sha = l.message_sha256
JOIN folders f ON f.id = l.folder_id
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
WHERE f.account_id = @account_id::bigint;

-- name: PurgeLastOf :many
-- Of the copies (#35), those without a location outside the account: the
-- purge deletes them.
SELECT k.sha::text AS sha256, k.store_id::bigint AS store_id
FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE NOT EXISTS (SELECT 1 FROM message_locations o
                  JOIN folders fo ON fo.id = o.folder_id
                  WHERE o.message_sha256 = k.sha AND o.store_id = k.store_id AND fo.account_id <> @account_id::bigint)
ORDER BY 1, 2;

-- name: InsertPurgeTombstones :execrows
-- No rule covers a purged message, so it has no end of a retention
-- period.
INSERT INTO deleted_messages (sha256, store_id, size, message_seq, archived_at, retain_until, locations, purge_id)
SELECT m.sha256, m.store_id, m.size, m.seq, m.created_at, NULL,
       (SELECT count(*) FROM message_locations l WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id),
       @purge_id::bigint
FROM messages m
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = m.store_id AND k.sha = m.sha256
ORDER BY m.seq;

-- name: InsertPurgeMarks :execrows
-- The deletion marks of a purge's batch (#539), after its tombstones and
-- before the account's locations go: every purged message, whether or not
-- it stays in other accounts, marked with the account and its customer
-- group (0: without an owner), and with its tombstone if it has one.
INSERT INTO deletion_marks (sha256, store_id, archived_at, account_ids, group_ids, purge_id, tombstone_id)
SELECT m.sha256, m.store_id, m.created_at, ARRAY[@account_id::bigint],
       ARRAY[(SELECT coalesce(o.group_id, 0) FROM accounts a LEFT JOIN users o ON o.id = a.owner_id
              WHERE a.id = @account_id::bigint)],
       @purge_id::bigint,
       (SELECT max(d.id) FROM deleted_messages d
        WHERE d.purge_id = @purge_id::bigint AND d.sha256 = m.sha256 AND d.store_id = m.store_id)
FROM messages m
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = m.store_id AND k.sha = m.sha256
ORDER BY m.sha256, m.store_id;

-- name: InsertPurgeDeletions :execrows
-- The deletion records of the attestation chain (#66), in the same
-- transaction as the tombstones.
INSERT INTO message_deletions (message_seq, sha256, reason)
SELECT m.seq, m.sha256, 'account_purge' FROM messages m
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = m.store_id AND k.sha = m.sha256
ORDER BY m.seq;

-- name: SetPurgeAccount :exec
-- Opens the retention guard for the unruled locations of this removed
-- account until the transaction ends.
SELECT set_config('mail_archive.purge_account', @account::text, true);

-- name: DeleteAccountLocationsOf :execrows
DELETE FROM message_locations l
USING folders f, (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE f.id = l.folder_id AND f.account_id = @account_id::bigint
  AND l.store_id = k.store_id AND l.message_sha256 = k.sha;

-- name: AddAccountPurgeCounts :exec
UPDATE account_purges
SET locations = locations + @locations::bigint, deleted = deleted + @deleted::int, kept = kept + @kept::int
WHERE id = @id;

-- name: FinishAccountPurge :execrows
UPDATE account_purges SET state = 'done', finished_at = now() WHERE id = @id AND state = 'confirmed';

-- name: CancelAccountPurge :execrows
UPDATE account_purges SET state = 'cancelled', finished_at = now(), note = @note
WHERE id = @id AND state = 'confirmed';
