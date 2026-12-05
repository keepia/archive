-- name: MessageExists :one
-- Whether any copy of the hash exists, in any store: only for attest
-- check, which works on the instance's chain (#35).
SELECT EXISTS (SELECT 1 FROM messages WHERE sha256 = $1);

-- name: StoreLookup :one
-- What a save of the hash into the account finds (#35): the account's
-- store S, whether S has a row of the hash, and the store of the row S
-- holds it through (store_holdings), -1 if none. Two primary key probes keyed
-- by S, so neither the statement nor its answer depends on what other
-- stores hold.
SELECT a.store_id,
       EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = @sha256::bpchar AND m.store_id = a.store_id) AS own,
       coalesce((SELECT h.row_store_id FROM store_holdings h WHERE h.store_id = a.store_id AND h.sha256 = @sha256::bpchar), -1)::bigint AS held_in
FROM accounts a WHERE a.id = @account_id;

-- name: StoreHoldingsOf :many
-- The hashes of a batch that the store holds through another store's row,
-- with that row's store: for saves without a lookup, under the account's
-- lock (primary key probes keyed by the store).
SELECT h.sha256::text AS sha256, h.row_store_id
FROM store_holdings h
WHERE h.store_id = @store_id AND h.sha256 = ANY (@shas::bpchar[]);

-- name: InsertMessage :execrows
-- Into the store store_id (#35): the saving account's store, or the store
-- of a row it holds (store_holdings).
INSERT INTO messages (store_id, sha256, size, message_id, subject, from_addr, sent_at, stored_path, body_text,
                      to_addr, cc_addr, attachment_names, has_attachment,
                      in_reply_to, reference_ids, thread_id, index_version)
VALUES (@store_id, @sha256, @size, NULLIF(@message_id::text, ''), NULLIF(@subject::text, ''),
        NULLIF(@from_addr::text, ''), @sent_at, @stored_path, @body_text::text,
        NULLIF(@to_addr::text, ''), NULLIF(@cc_addr::text, ''), NULLIF(@attachment_names::text, ''),
        @has_attachment, NULLIF(@in_reply_to::text, ''), @reference_ids::text[], NULLIF(@thread_id::text, ''),
        @index_version)
ON CONFLICT (sha256, store_id) DO NOTHING;

-- name: ListUnindexed :many
-- Messages extracted by an older version, in primary key order after the
-- last one seen (the whole key, so that two copies of a hash in two
-- stores are both returned, #35), so a full pass reads the table once.
-- The bpchar cast lets the primary key index seek to the start of each
-- batch.
SELECT sha256, store_id, stored_path FROM messages
WHERE index_version < @index_version AND (sha256, store_id) > (@after::bpchar, @after_store::bigint)
ORDER BY sha256, store_id
LIMIT @row_limit;

-- name: HasUnindexed :one
SELECT EXISTS (SELECT 1 FROM messages WHERE index_version < @index_version);

-- name: SetIndexData :execrows
-- Never overwrites a row that a newer version already extracted.
UPDATE messages
SET body_text = @body_text::text, to_addr = NULLIF(@to_addr::text, ''), cc_addr = NULLIF(@cc_addr::text, ''),
    attachment_names = NULLIF(@attachment_names::text, ''), has_attachment = @has_attachment,
    in_reply_to = NULLIF(@in_reply_to::text, ''), reference_ids = @reference_ids::text[],
    thread_id = NULLIF(@thread_id::text, ''), index_version = @index_version
WHERE sha256 = @sha256 AND store_id = @store_id AND index_version < @index_version;

-- name: UpsertLocation :one
-- A location stored again (a UIDVALIDITY that returned to an old value) is
-- on the server again. It keeps its attachment_text_ok: the conflict
-- never changes the message (store/attachmentflag.go decides the flag of
-- a new one). Returns whether the location is new. The location is on the
-- row (store_id, message_sha256).
INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid, flags, internal_date, attachment_text_ok)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (folder_id, uidvalidity, uid)
DO UPDATE SET flags = EXCLUDED.flags, last_seen_at = now(), gone_at = NULL
RETURNING (xmax = 0)::boolean AS inserted;

-- name: GetMessage :one
-- One copy of a message (#35).
SELECT sha256, store_id, size, message_id, subject, from_addr, sent_at, stored_path
FROM messages WHERE sha256 = @sha256 AND store_id = @store_id;

-- name: CountMessages :one
-- Unique messages: two copies of one in two stores count once (#35).
SELECT count(DISTINCT sha256) FROM messages;

-- name: CountOwnedMessages :one
-- Unique messages found in the user's accounts.
SELECT count(DISTINCT l.message_sha256) FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
WHERE a.owner_id = $1;

-- name: AccountHeldMessages :many
-- Hashes of a batch that the account of the folder holds already, in any
-- of its folders (gone locations included). Driven from the account's
-- folders: one probe of message_locations_folder_sha_idx per folder and
-- hash, so the cost does not depend on how many other accounts hold the
-- same bytes.
SELECT DISTINCT l.message_sha256::text AS sha256
FROM folders f
JOIN LATERAL (
    SELECT ml.message_sha256 FROM message_locations ml
    WHERE ml.folder_id = f.id AND ml.message_sha256 = ANY (@shas::bpchar[])
) l ON true
WHERE f.account_id = (SELECT a.account_id FROM folders a WHERE a.id = @folder_id);


-- name: MessageCopies :many
-- The stores that have a row of the hash (#35, part 2: one copy per store
-- that archived it).
SELECT store_id FROM messages WHERE sha256 = @sha256::bpchar ORDER BY store_id;

-- name: MessageCopyNumbers :many
-- The rows of a hash with their seq and the seq they were split from
-- (#35, part 3), by seq: for the attestation check's notes.
SELECT store_id, seq, coalesce(split_from_seq, 0)::bigint AS split_from_seq
FROM messages WHERE sha256 = @sha256::bpchar ORDER BY seq;
