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
-- lock. One primary key probe per hash, by the store and the hash; OFFSET 0
-- keeps it one, however large the batch is (pklnx/archivum#266).
SELECT h.sha256::text AS sha256, h.row_store_id
FROM unnest(@shas::bpchar[]) AS k (sha)
CROSS JOIN LATERAL (
    SELECT x.sha256, x.row_store_id FROM store_holdings x
    WHERE x.store_id = @store_id AND x.sha256 = k.sha
    OFFSET 0
) h;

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

-- name: InsertSealedMessage :execrows
-- A sealed row (#22, crypt_version 1) into the account store of an
-- account whose content encryption is enabling or on: every plaintext
-- content column empty, the content in sealed_meta and sealed_body, the
-- keyed tokens and tags. The form is decided in Go before (the form rule,
-- store/content_write.go); the CHECK and the triggers only back it.
INSERT INTO messages (store_id, sha256, size, sent_at, stored_path, has_attachment, index_version, body_text,
                      reference_ids, crypt_version, crypt_key_id, sealed_meta, sealed_body, tokens,
                      id_tag, in_reply_to_tag, reference_tags, thread_tag)
VALUES (@store_id, @sha256, @size, @sent_at, @stored_path, @has_attachment, @index_version, NULL,
        '{}', 1, @crypt_key_id, @sealed_meta, sqlc.narg(sealed_body), array_to_tsvector(@tokens::text[]),
        sqlc.narg(id_tag), sqlc.narg(in_reply_to_tag), @reference_tags::text[], sqlc.narg(thread_tag))
ON CONFLICT (sha256, store_id) DO NOTHING;

-- name: ContentLexemes :many
-- The full-text lexemes of a batch of sealed rows, as the generated search
-- columns compute them (00002, 00033): subject in simple, german and
-- english, sender in simple, body in all three, collapsed into one set
-- per row (tsvector concatenation merges equal lexemes). Go turns them
-- into tokens; nothing is stored here. ord counts from 1.
-- The three arrays have one element per row.
-- Linear in the number of texts and streams: no subscript into the arrays
-- (O(i) each), no ORDER BY and no join, so PostgreSQL neither sorts nor
-- materialises the texts or lexemes into temporary files. Rows come in any
-- order; Go places them by ord.
SELECT x.ord::bigint AS ord,
       tsvector_to_array(
           to_tsvector('simple', x.subject) || to_tsvector('german', x.subject) || to_tsvector('english', x.subject) ||
           to_tsvector('simple', x.sender) ||
           to_tsvector('simple', x.body) || to_tsvector('german', x.body) || to_tsvector('english', x.body))::text[] AS lexemes
FROM (SELECT generate_subscripts(@subjects::text[], 1) AS ord, unnest(@subjects::text[]) AS subject,
             unnest(@senders::text[]) AS sender, unnest(@bodies::text[]) AS body) x;

-- name: LockStoreAccounts :many
-- The accounts of the account stores among stores, in id order, FOR KEY
-- SHARE: the lock the content triggers take (content_store_on), taken
-- before any row of the stores, so a writer of attachment texts or index
-- data locks in the order a purge does (the account FOR UPDATE, then its
-- rows) and cannot deadlock with it. Group stores and store 0 have none.
SELECT a.id, a.content_encryption FROM accounts a
WHERE a.id IN (SELECT s.account_id FROM message_stores s WHERE s.id = ANY (@stores::bigint[]) AND s.account_id IS NOT NULL)
ORDER BY a.id
FOR KEY SHARE;

-- name: LockMessageForIndex :one
-- A row for SetIndexData, FOR NO KEY UPDATE (it is then updated): a
-- conversion of the row (FOR UPDATE) either ends before, and its new form
-- is read here, or waits for the reindex.
SELECT crypt_version, crypt_key_id, sealed_meta, index_version FROM messages
WHERE sha256 = @sha256 AND store_id = @store_id
FOR NO KEY UPDATE;

-- name: SetSealedIndexData :execrows
-- The index data of a sealed row, resealed (#22); the caller holds the row
-- (LockMessageForIndex).
UPDATE messages
SET has_attachment = @has_attachment, index_version = @index_version, crypt_key_id = @crypt_key_id,
    sealed_meta = @sealed_meta, sealed_body = sqlc.narg(sealed_body), tokens = array_to_tsvector(@tokens::text[]),
    id_tag = sqlc.narg(id_tag), in_reply_to_tag = sqlc.narg(in_reply_to_tag), reference_tags = @reference_tags::text[],
    thread_tag = sqlc.narg(thread_tag)
WHERE sha256 = @sha256 AND store_id = @store_id AND crypt_version = 1 AND index_version < @index_version;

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
-- One copy of a message (#35). A sealed row's (#22) content is in
-- sealed_meta, opened in Go.
SELECT sha256, store_id, size, message_id, subject, from_addr, sent_at, stored_path, crypt_version, sealed_meta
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
-- of its folders (gone locations included). The scan of GroupHasLocations,
-- over the account's folders. Runs in folderLookup.
SELECT DISTINCT l.message_sha256::text AS sha256
FROM (
    SELECT ml.message_sha256 FROM message_locations ml
    WHERE ml.folder_id = ANY (ARRAY(
            SELECT f.id FROM folders f
            WHERE f.account_id = (SELECT a.account_id FROM folders a WHERE a.id = @folder_id)))
      AND ml.message_sha256 = ANY (ARRAY(SELECT unnest(@shas::bpchar[])))
    ORDER BY ml.folder_id, ml.message_sha256
    OFFSET 0
) l;

-- name: MessageCopies :many
-- The stores that have a row of the hash (#35, part 2: one copy per store
-- that archived it).
SELECT store_id FROM messages WHERE sha256 = @sha256::bpchar ORDER BY store_id;

-- name: MessageCopyNumbers :many
-- The rows of a hash with their seq and the seq they were split from
-- (#35, part 3), by seq: for the attestation check's notes.
SELECT store_id, seq, coalesce(split_from_seq, 0)::bigint AS split_from_seq
FROM messages WHERE sha256 = @sha256::bpchar ORDER BY seq;
