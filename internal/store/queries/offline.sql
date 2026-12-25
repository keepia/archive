-- Offline copies: the change log and its feed (00060, pklnx/archivum#245;
-- store/offline.go and offline_feed.go). A position is a pair (xid, id):
-- the transaction of an entry, then its id. Reads of the feed run in one
-- REPEATABLE READ, read-only transaction and stop before the snapshot's
-- oldest open transaction.
--
-- offline_accounts are the accounts of an OfflineScope: whole accounts of
-- the user, never restricted to folders, a period or addresses.

-- name: OfflineFeedExists :one
-- False in a restored database from before 00060.
SELECT (to_regclass('offline_feed') IS NOT NULL)::boolean;

-- name: OfflineFeedState :one
-- The feed as this snapshot sees it. Every transaction below oldest_open
-- has ended; none at or above next_xid had one when it was taken.
SELECT f.epoch, f.horizon, pg_snapshot_xmin(pg_current_snapshot())::xid8 AS oldest_open,
       pg_snapshot_xmax(pg_current_snapshot())::xid8 AS next_xid
FROM offline_feed f;

-- name: LockOfflineFeed :one
-- Before a new epoch or a pruning changes the log.
SELECT epoch, identity, offline_feed_identity()::text AS current_identity FROM offline_feed FOR UPDATE;

-- name: ResetOfflineFeed :exec
-- A new epoch for a database that may be another one: with an empty log
-- (DeleteOfflineChanges, in the same transaction) no transaction id of
-- the old one is left.
UPDATE offline_feed SET epoch = gen_random_uuid(), horizon = '0'::xid8, identity = offline_feed_identity();

-- name: DeleteOfflineChanges :execrows
DELETE FROM offline_changes;

-- name: ReplaceOfflineEpoch :execrows
-- A new epoch only while the epoch is still the given one; log and
-- horizon fit the transaction counter and stay.
UPDATE offline_feed SET epoch = gen_random_uuid() WHERE epoch = @epoch;

-- name: PruneOfflineChanges :many
-- Up to row_limit entries older than keep_days, of ended transactions only.
-- The caller holds the feed's row and raises the horizon.
DELETE FROM offline_changes c
WHERE c.id IN (SELECT o.id FROM offline_changes o
               WHERE o.at < now() - make_interval(days => @keep_days::int)
                 AND o.xid < pg_snapshot_xmin(pg_current_snapshot())
               ORDER BY o.at, o.id
               LIMIT @row_limit)
RETURNING c.xid;

-- name: RaiseOfflineHorizon :exec
UPDATE offline_feed SET horizon = greatest(horizon, @xid::xid8);

-- name: OfflineFeedWaiting :one
-- The seconds since the oldest change that the feed holds back, because a
-- transaction that began before it is still open; 0 without one. The first
-- entry of each account, store and user, through their indexes.
SELECT coalesce(extract(epoch FROM clock_timestamp() - min(w.at)), 0)::float8 AS seconds
FROM (
    SELECT c.at FROM accounts a
    CROSS JOIN LATERAL (SELECT o.at FROM offline_changes o
                        WHERE o.account_id = a.id AND o.xid >= pg_snapshot_xmin(pg_current_snapshot())
                        ORDER BY o.xid, o.id LIMIT 1) c
    UNION ALL
    SELECT c.at FROM message_stores s
    CROSS JOIN LATERAL (SELECT o.at FROM offline_changes o
                        WHERE o.store_id = s.id AND o.xid >= pg_snapshot_xmin(pg_current_snapshot())
                        ORDER BY o.xid, o.id LIMIT 1) c
    UNION ALL
    SELECT c.at FROM users u
    CROSS JOIN LATERAL (SELECT o.at FROM offline_changes o
                        WHERE o.user_id = u.id AND o.xid >= pg_snapshot_xmin(pg_current_snapshot())
                        ORDER BY o.xid, o.id LIMIT 1) c
) w;

-- name: DeviceFeedPosition :one
-- annotates: the device has the scope for the user's own tags and notes.
SELECT feed_xid, feed_epoch, ('annotate' = ANY (scopes))::boolean AS annotates FROM devices WHERE id = @id AND user_id = @user_id;

-- name: LockDeviceFeed :one
-- Before SetDeviceFeedPosition, as a statement of its own: the next one
-- then sees every epoch committed before the lock was granted.
SELECT id FROM devices WHERE id = @id FOR NO KEY UPDATE;

-- name: SetDeviceFeedPosition :execrows
-- The position handed out next, under LockDeviceFeed; it only rises within
-- an epoch. 0 rows: the epoch is not the current one any more.
UPDATE devices
SET feed_xid = CASE WHEN feed_epoch = @epoch THEN greatest(feed_xid, @xid::xid8) ELSE @xid::xid8 END,
    feed_epoch = @epoch, feed_at = now()
WHERE devices.id = @id AND EXISTS (SELECT 1 FROM offline_feed f WHERE f.epoch = @epoch);

-- name: OfflineBlockedAccounts :many
-- The user's accounts whose group rules out offline copies of its
-- encrypted accounts; a switch that has not ended counts as encrypted.
SELECT a.id FROM accounts a
JOIN users u ON u.id = a.owner_id
JOIN customer_groups g ON g.id = u.group_id
WHERE a.owner_id = @user_id::bigint AND a.content_encryption <> 'off' AND g.no_offline_copies;

-- name: OfflineFolders :many
-- The folders of the accounts, as the devices see them.
SELECT f.id, f.account_id, f.name, f.delimiter, f.uidvalidity
FROM folders f WHERE f.account_id = ANY (@offline_accounts::bigint[])
ORDER BY f.account_id, f.id;

-- name: OfflineStores :many
-- Every store the accounts' locations can be in: the store each writes
-- into and, while that store still holds rows of others, store 0 and the
-- store the account was separated from (00048, 00049).
SELECT a.store_id FROM accounts a WHERE a.id = ANY (@offline_accounts::bigint[])
UNION
SELECT r.store_id FROM accounts a
CROSS JOIN LATERAL (SELECT 0::bigint AS store_id
                    UNION ALL
                    SELECT p.from_store FROM store_separations p WHERE p.account_id = a.id) r
WHERE a.id = ANY (@offline_accounts::bigint[])
  AND EXISTS (SELECT 1 FROM store_holdings h WHERE h.store_id = a.store_id);

-- name: OfflineLocationChanges :many
-- The location entries of the accounts after a position, oldest first; one
-- range of offline_changes_account_idx per account.
SELECT c.xid, c.id, c.location_id::bigint AS location_id
FROM unnest(@offline_accounts::bigint[]) AS a (id)
CROSS JOIN LATERAL (
    SELECT o.xid, o.id, o.location_id FROM offline_changes o
    WHERE o.account_id = a.id AND (o.xid, o.id) > (@after_xid::xid8, @after_id::bigint) AND o.xid < @until_xid::xid8
    ORDER BY o.xid, o.id
    LIMIT @row_limit
) c
ORDER BY c.xid, c.id
LIMIT @row_limit;

-- name: OfflineTextBound :one
-- The position of the scan_limit-th text entry of the stores after a
-- position (skip is scan_limit - 1): a page reads no further. No row when
-- there are fewer.
SELECT c.xid, c.id
FROM unnest(@stores::bigint[]) AS s (id)
CROSS JOIN LATERAL (
    SELECT o.xid, o.id FROM offline_changes o
    WHERE o.store_id = s.id AND (o.xid, o.id) > (@after_xid::xid8, @after_id::bigint) AND o.xid < @until_xid::xid8
    ORDER BY o.xid, o.id
    LIMIT @scan_limit
) c
ORDER BY c.xid, c.id
OFFSET @skip LIMIT 1;

-- name: OfflineTextChanges :many
-- The text entries among the first scan_limit of the stores that concern
-- a location of the accounts, oldest first, with those locations. An
-- attachment text concerns only the locations that show it. Entries of
-- other users' copies are skipped here.
SELECT c.xid, c.id, l.ids::bigint[] AS location_ids
FROM (
    SELECT t.xid, t.id, t.kind, t.store_id, t.sha256
    FROM unnest(@stores::bigint[]) AS s (id)
    CROSS JOIN LATERAL (
        SELECT o.xid, o.id, o.kind, o.store_id, o.sha256 FROM offline_changes o
        WHERE o.store_id = s.id AND (o.xid, o.id) > (@after_xid::xid8, @after_id::bigint) AND o.xid < @until_xid::xid8
        ORDER BY o.xid, o.id
        LIMIT @scan_limit
    ) t
    ORDER BY t.xid, t.id
    LIMIT @scan_limit
) c
CROSS JOIN LATERAL (
    SELECT array_agg(x.id ORDER BY x.id) AS ids
    FROM message_locations x
    JOIN folders f ON f.id = x.folder_id
    WHERE x.message_sha256 = c.sha256 AND x.store_id = c.store_id AND f.account_id = ANY (@offline_accounts::bigint[])
      AND (c.kind = 2 OR x.attachment_text_ok)
) l
WHERE l.ids IS NOT NULL
ORDER BY c.xid, c.id
LIMIT @row_limit;

-- name: OfflineAnnotationEntries :many
-- The next entries about the user's own tags and notes after a position,
-- oldest first, whether their message is in the accounts or not.
SELECT o.xid, o.id, o.sha256::text AS sha256 FROM offline_changes o
WHERE o.user_id = @user_id::bigint AND (o.xid, o.id) > (@after_xid::xid8, @after_id::bigint) AND o.xid < @until_xid::xid8
ORDER BY o.xid, o.id
LIMIT @row_limit;

-- name: OfflineHashLocations :many
-- The locations of the messages in the accounts. One index scan over the
-- accounts' folders and the hashes, as OfflineFiles, and like it only after
-- LocalHashLookup: the work depends on these folders alone, and the
-- ORDER BY holds the plan.
SELECT l.id, l.message_sha256::text AS sha256
FROM message_locations l
WHERE l.folder_id = ANY (ARRAY(SELECT f.id FROM folders f WHERE f.account_id = ANY (@offline_accounts::bigint[])))
  AND l.message_sha256 = ANY (ARRAY(SELECT unnest(@hashes::bpchar[])))
ORDER BY l.folder_id, l.message_sha256;

-- name: OfflineLocations :many
-- The state of the locations among ids that are in the accounts, with what
-- their text tag and envelope value are made of (store.textTag,
-- store.envelopeValue). parts lists the copy's attachment texts, only for
-- a location that shows them, and is empty without any.
SELECT l.id, f.account_id, l.folder_id, l.message_sha256::text AS sha256, l.store_id, l.uidvalidity, l.uid, l.flags,
       l.internal_date, l.gone_at, m.size, m.sent_at, m.sort_at, m.created_at, m.index_version,
       coalesce(t.parts, '')::text AS parts, coalesce(s.version, 0)::smallint AS attachment_version, e.revision AS envelope_revision
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
LEFT JOIN envelopes e ON e.location_id = l.id
LEFT JOIN attachment_index_state s ON s.message_sha256 = l.message_sha256 AND s.store_id = l.store_id
LEFT JOIN LATERAL (
    SELECT string_agg(format('%s:%s:%s', a.part_index, a.status, a.ocr_version), ',' ORDER BY a.part_index)::text AS parts
    FROM attachment_texts a
    WHERE l.attachment_text_ok AND a.message_sha256 = l.message_sha256 AND a.store_id = l.store_id
) t ON true
WHERE l.id = ANY (@ids::bigint[]) AND f.account_id = ANY (@offline_accounts::bigint[]);

-- name: OfflineWalk :many
-- The next locations of an account by folder, UIDVALIDITY and UID, through
-- the unique index of message_locations, one range per folder.
SELECT l.id, l.folder_id, l.uidvalidity, l.uid
FROM folders f
CROSS JOIN LATERAL (
    SELECT x.id, x.folder_id, x.uidvalidity, x.uid FROM message_locations x
    WHERE x.folder_id = f.id
      AND (x.folder_id, x.uidvalidity, x.uid) > (@after_folder::bigint, @after_uidvalidity::bigint, @after_uid::bigint)
    ORDER BY x.folder_id, x.uidvalidity, x.uid
    LIMIT @row_limit
) l
WHERE f.account_id = @account_id AND f.id >= @after_folder::bigint
ORDER BY f.id, l.uidvalidity, l.uid
LIMIT @row_limit;

-- name: OfflineDeviceLive :one
-- Whether the user's device may still fetch: it can have been revoked, or
-- its user locked, while the request waited for its turn.
SELECT EXISTS (
    SELECT 1 FROM devices d
    JOIN users u ON u.id = d.user_id
    WHERE d.id = @id AND d.user_id = @user_id AND d.offline_copy AND 'read' = ANY (d.scopes)
      AND d.revoked_at IS NULL AND d.refresh_expires_at > now() AND u.locked_at IS NULL AND NOT u.is_auditor
)::boolean;

-- name: OfflineTextSizes :many
-- The stored length of the text each location shows, read before the text
-- itself: the attachment texts only of a location that shows them.
SELECT l.id, (coalesce(octet_length(m.body_text), 0) + coalesce(octet_length(m.sealed_body), 0) + coalesce(octet_length(m.sealed_meta), 0)
       + coalesce(octet_length(m.subject), 0) + coalesce(octet_length(m.from_addr), 0) + coalesce(octet_length(m.to_addr), 0)
       + coalesce(octet_length(m.cc_addr), 0) + coalesce(octet_length(m.attachment_names), 0)
       + coalesce(octet_length(m.message_id), 0) + coalesce(octet_length(m.in_reply_to), 0) + pg_column_size(m.reference_ids)
       + coalesce(t.size, 0))::bigint AS size
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
LEFT JOIN LATERAL (
    SELECT sum(coalesce(octet_length(a.body_text), 0) + coalesce(octet_length(a.sealed), 0) + octet_length(a.filename)) AS size
    FROM attachment_texts a
    WHERE l.attachment_text_ok AND a.message_sha256 = l.message_sha256 AND a.store_id = l.store_id
) t ON true
WHERE l.id = ANY (@ids::bigint[]) AND f.account_id = ANY (@offline_accounts::bigint[]);

-- name: OfflineTexts :many
-- The text of each location but its attachment texts. A sealed row (#22)
-- has its content in sealed_meta and sealed_body, opened in Go.
SELECT l.id, l.store_id, m.message_id, m.in_reply_to, m.reference_ids, m.thread_id, m.subject, m.from_addr, m.to_addr, m.cc_addr,
       m.attachment_names, m.has_attachment, m.body_text, m.index_version, m.crypt_version, m.sealed_meta, m.sealed_body
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
WHERE l.id = ANY (@ids::bigint[]) AND f.account_id = ANY (@offline_accounts::bigint[]);

-- name: OfflineAttachmentTexts :many
-- The attachment texts of the locations that show them.
SELECT l.id, a.part_index, a.status, a.filename, a.body_text, a.crypt_version, a.sealed
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN attachment_texts a ON a.message_sha256 = l.message_sha256 AND a.store_id = l.store_id
WHERE l.id = ANY (@ids::bigint[]) AND f.account_id = ANY (@offline_accounts::bigint[]) AND l.attachment_text_ok
ORDER BY l.id, a.part_index;

-- name: OfflineEnvelopeSizes :many
-- The stored length of the envelopes, as OfflineTextSizes.
SELECT e.location_id, (coalesce(octet_length(e.mail_from), 0) + coalesce(octet_length(e.rcpt_text), 0) + octet_length(e.helo)
       + coalesce(octet_length(e.sealed), 0))::bigint AS size
FROM envelopes e
JOIN message_locations l ON l.id = e.location_id
JOIN folders f ON f.id = l.folder_id
WHERE e.location_id = ANY (@ids::bigint[]) AND f.account_id = ANY (@offline_accounts::bigint[]);

-- name: OfflineEnvelopes :many
-- The envelopes of locations in the user's own smtp accounts.
SELECT e.location_id, e.mail_from, e.rcpt_to, e.received_at, e.client_ip, e.helo, e.crypt_version, e.sealed
FROM envelopes e
JOIN message_locations l ON l.id = e.location_id
JOIN folders f ON f.id = l.folder_id
WHERE e.location_id = ANY (@ids::bigint[]) AND f.account_id = ANY (@offline_accounts::bigint[]);

-- name: OfflineFiles :many
-- One copy of each message that the accounts hold: that of its first
-- location. The hash alone opens nothing.
--
-- One index scan over the accounts' folders and the hashes, so that the
-- work depends only on these folders (pklnx/archivum#262). The ORDER BY in
-- l holds the plan: after LocalHashLookup, which it runs after, only
-- message_locations_folder_sha_idx gives this order; without it the planner
-- can take the index over the hash alone and read the locations of all
-- accounts.
WITH l AS MATERIALIZED (
    SELECT pl.id, pl.folder_id, pl.store_id, pl.message_sha256
    FROM message_locations pl
    WHERE pl.folder_id = ANY (ARRAY(SELECT pf.id FROM folders pf WHERE pf.account_id = ANY (@offline_accounts::bigint[])))
      AND pl.message_sha256 = ANY (ARRAY(SELECT unnest(@hashes::bpchar[])))
    ORDER BY pl.folder_id, pl.message_sha256)
SELECT DISTINCT ON (l.message_sha256) l.message_sha256::text AS sha256, l.store_id, f.account_id, m.size, m.sort_at
FROM l
JOIN folders f ON f.id = l.folder_id
CROSS JOIN LATERAL (
    SELECT mm.size, mm.sort_at FROM messages mm
    WHERE mm.sha256 = l.message_sha256 AND mm.store_id = l.store_id
    LIMIT 1) m
WHERE f.account_id = ANY (@offline_accounts::bigint[])
ORDER BY l.message_sha256, l.id;
