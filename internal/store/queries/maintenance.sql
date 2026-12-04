-- name: ListMessagesAfter :many
-- One page of all message rows by hash and store, for verify: the cursor
-- is the whole key, so two copies of a hash in two stores are both
-- returned (#35).
SELECT sha256, store_id, size, stored_path FROM messages
WHERE (sha256, store_id) > (@after::bpchar, @after_store::bigint)
ORDER BY sha256, store_id
LIMIT @page_size;

-- name: ExistingMessages :many
-- The copies of the list (#35) that have a messages row.
SELECT m.sha256::text AS sha256, m.store_id FROM messages m
JOIN (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k ON k.store_id = m.store_id AND k.sha = m.sha256;

-- name: LocationsOfMessages :many
-- Where copies of messages were found, to tell owners what to restore:
-- the locations of each copy (#35).
SELECT l.message_sha256::text AS sha256, l.store_id, coalesce(u.name, '') AS owner, a.name AS account,
       f.name AS folder, l.uidvalidity, l.uid
FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
JOIN message_locations l ON l.message_sha256 = k.sha AND l.store_id = k.store_id
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
LEFT JOIN users u ON u.id = a.owner_id
ORDER BY l.message_sha256, l.store_id, u.name, a.name, f.name, l.uidvalidity, l.uid;

-- name: MaxLocationID :one
SELECT coalesce(max(id), 0)::bigint FROM message_locations;

-- name: ListExportFolders :many
-- The folders of the given accounts, only if they belong to owner (NULL for
-- accounts without owner). An empty folder name means all folders.
SELECT f.id, a.name AS account, f.name AS folder
FROM folders f
JOIN accounts a ON a.id = f.account_id
WHERE a.id = ANY(@account_ids::bigint[])
  AND a.owner_id IS NOT DISTINCT FROM sqlc.narg('owner')::bigint
  AND (@folder::text = '' OR f.name = @folder::text)
ORDER BY a.name, f.name, f.id;

-- name: ListExportLocations :many
-- One page of a folder's locations up to max_id, by (uidvalidity, uid), with
-- the same owner check as ListExportFolders.
SELECT l.message_sha256::text AS sha256, l.store_id, l.uidvalidity, l.uid, l.flags, l.internal_date,
       m.sent_at, m.size
FROM message_locations l
JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
WHERE l.folder_id = @folder_id
  AND a.owner_id IS NOT DISTINCT FROM sqlc.narg('owner')::bigint
  AND l.id <= @max_id::bigint
  AND (l.uidvalidity, l.uid) > (@after_uidvalidity::bigint, @after_uid::bigint)
ORDER BY l.uidvalidity, l.uid
LIMIT @page_size;
