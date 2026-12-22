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
        END)::text AS relation
FROM messages m
WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = ANY (@thread_keys::text[])
       OR m.message_id = sqlc.narg(in_reply_to)::text
       OR m.crypt_version > 0 AND m.id_tag = ANY (@in_reply_to_tags::text[])
       OR m.in_reply_to = sqlc.narg(message_id)::text
       OR m.reference_ids @> ARRAY[sqlc.narg(message_id)::text]
       OR m.crypt_version > 0 AND m.in_reply_to_tag = ANY (@message_id_tags::text[])
       OR m.crypt_version > 0 AND m.reference_tags && @message_id_tags::text[])
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[])))
  -- One row per message (#35): the copy with the lowest store id that has
  -- a location in the scope; store 0 needs no lookup.
  AND (m.store_id = 0 OR NOT EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))))
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)
ORDER BY m.sort_at DESC, m.sha256 DESC
LIMIT @row_limit;

-- name: CountConversation :one
SELECT count(*)::bigint
FROM messages m
WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = ANY (@thread_keys::text[])
       OR m.message_id = sqlc.narg(in_reply_to)::text
       OR m.crypt_version > 0 AND m.id_tag = ANY (@in_reply_to_tags::text[])
       OR m.in_reply_to = sqlc.narg(message_id)::text
       OR m.reference_ids @> ARRAY[sqlc.narg(message_id)::text]
       OR m.crypt_version > 0 AND m.in_reply_to_tag = ANY (@message_id_tags::text[])
       OR m.crypt_version > 0 AND m.reference_tags && @message_id_tags::text[])
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[])))
  -- One row per message (#35): the copy with the lowest store id that has
  -- a location in the scope; store 0 needs no lookup.
  AND (m.store_id = 0 OR NOT EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))))
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz);
