-- The conversation of a message: the other messages of its thread, plus one
-- hop of direct links that need no common thread ID: the parent (its
-- Message-ID is the message's In-Reply-To) and the replies (their
-- In-Reply-To or References name the message's Message-ID). Only messages
-- found in one of the scope's accounts (own or shared), in a folder and the
-- period of the scope (#393).
--
-- The message's own values come from Go, which read and, for a sealed row
-- (#22), opened it: thread_keys is its thread key on plaintext rows (the
-- thread ID, or its hash without one) and, with a thread ID, its tags under
-- every open content key, the thread key of sealed rows; message_id and
-- in_reply_to are its Message-ID and In-Reply-To, compared with plaintext
-- rows, and message_id_tags and in_reply_to_tags their tags, compared with
-- sealed rows. So a conversation is found across both forms and across
-- content keys.

-- name: ListConversation :many
-- The newest row_limit members, newest first; the caller reverses them.
-- total counts them all, also those beyond the limit.
--
-- One row per message (#35): the copy with the lowest store id that has a
-- location in the scope. The links are found through indexes over the whole
-- archive, so rows of messages outside the scope are read and dropped here
-- (pklnx/archivum#264). The work must not hang on the planner's estimate,
-- which is wrong for a thread newer than the statistics. What holds it:
--   - found is materialized and its stores are compared after it: otherwise
--     the planner may also read every message of those stores;
--   - the inner OFFSET 0 keeps the search for a message's locations by its
--     hash: without statistics it otherwise goes through the scope's folders
--     for every message;
--   - o.n = 1 searches the locations of a hash once, not once per copy;
--   - found is read by one scan, and window functions hand the result to the
--     other copies: a join with found can grow with the square of the thread.
-- Runs after LocalHashLookup.
WITH found AS MATERIALIZED (
    -- Every linked message, read once.
    SELECT m.sha256, m.store_id, m.subject, m.from_addr, m.sent_at, m.sort_at, m.crypt_version, m.sealed_meta,
           m.message_id, m.id_tag, m.in_reply_to, m.in_reply_to_tag, m.reference_ids, m.reference_tags
    FROM messages m
    WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = ANY (@thread_keys::text[])
           OR m.message_id = sqlc.narg(in_reply_to)::text
           OR m.crypt_version > 0 AND m.id_tag = ANY (@in_reply_to_tags::text[])
           OR m.in_reply_to = sqlc.narg(message_id)::text
           OR m.reference_ids @> ARRAY[sqlc.narg(message_id)::text]
           OR m.crypt_version > 0 AND m.in_reply_to_tag = ANY (@message_id_tags::text[])
           OR m.crypt_version > 0 AND m.reference_tags && @message_id_tags::text[]))
SELECT m.sha256, m.subject, m.from_addr, m.sent_at, m.sort_at,
       -- A sealed row (#22): subject and sender are in sealed_meta, opened
       -- in Go.
       m.store_id, m.crypt_version, m.sealed_meta,
       -- A plaintext row compares Message-IDs (NULL on sealed rows), a
       -- sealed row their tags (NULL on plaintext rows).
       (CASE
            WHEN m.sha256 = @sha256 THEN 'self'
            WHEN m.message_id = sqlc.narg(in_reply_to)::text OR m.id_tag = ANY (@in_reply_to_tags::text[]) THEN 'parent'
            WHEN m.in_reply_to = sqlc.narg(message_id)::text OR m.reference_ids @> ARRAY[sqlc.narg(message_id)::text]
                 OR m.in_reply_to_tag = ANY (@message_id_tags::text[]) OR m.reference_tags && @message_id_tags::text[] THEN 'reply'
            ELSE 'thread'
        END)::text AS relation,
       count(*) OVER () AS total
FROM (
    -- held_store: the lowest store in which the scope has a location of the
    -- hash. Looked up for the first copy only (n = 1).
    SELECT o.*, max(x.store_id) OVER (PARTITION BY o.sha256) AS held_store
    FROM (
        SELECT fo.*, row_number() OVER (PARTITION BY fo.sha256 ORDER BY fo.store_id) AS n
        FROM found fo
        -- The stores the accounts' locations can be in, as in OfflineStores.
        WHERE fo.store_id = ANY (ARRAY(
            SELECT a.store_id FROM accounts a WHERE a.id = ANY (@accounts::bigint[])
            UNION
            SELECT r.store_id FROM accounts a
            CROSS JOIN LATERAL (SELECT 0::bigint AS store_id
                                UNION ALL
                                SELECT p.from_store FROM store_separations p WHERE p.account_id = a.id) r
            WHERE a.id = ANY (@accounts::bigint[])
              AND EXISTS (SELECT 1 FROM store_holdings h WHERE h.store_id = a.store_id)))) o
    LEFT JOIN LATERAL (
        SELECT min(l.store_id) AS store_id
        FROM (SELECT ml.id, ml.folder_id, ml.store_id FROM message_locations ml
              WHERE ml.message_sha256 = o.sha256 AND o.n = 1
              OFFSET 0) l
        JOIN folders f ON f.id = l.folder_id
        WHERE f.account_id = ANY (@accounts::bigint[])
          AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))) x ON true) m
WHERE m.store_id = m.held_store
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)
ORDER BY m.sort_at DESC, m.sha256 DESC
LIMIT @row_limit;
