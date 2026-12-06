-- The conversation of a message: the other messages of its thread, plus one
-- hop of direct links that need no common thread ID: the parent (its
-- Message-ID is the message's In-Reply-To) and the replies (their
-- In-Reply-To or References name the message's Message-ID). Only messages
-- found in one of the scope's accounts (own or shared), in a folder and the
-- period of the scope (#393).

-- name: ListConversation :many
-- The newest row_limit members, newest first; the caller reverses them.
WITH me AS (
    SELECT x.sha256, x.message_id, x.in_reply_to, COALESCE(x.thread_id, x.thread_tag, x.sha256)::text AS thread_key,
           x.id_tag, x.in_reply_to_tag
    -- One copy (#35): all copies of a hash have the same fields.
    FROM messages x WHERE x.sha256 = @sha256
    ORDER BY x.store_id LIMIT 1
)
SELECT m.sha256, m.subject, m.from_addr, m.sent_at, m.sort_at,
       -- A sealed row (#22): subject and sender are in sealed_meta, opened
       -- in Go.
       m.store_id, m.crypt_version, m.sealed_meta,
       -- Between two sealed rows the relation compares the tags of their
       -- Message-IDs (NULL on plaintext rows). Members linked only by
       -- tags, and links between a sealed and a plaintext row, come with
       -- #50.
       (CASE
            WHEN m.sha256 = me.sha256 THEN 'self'
            WHEN m.message_id = me.in_reply_to OR m.id_tag = me.in_reply_to_tag THEN 'parent'
            WHEN m.in_reply_to = me.message_id OR m.reference_ids @> ARRAY[me.message_id]
                 OR m.in_reply_to_tag = me.id_tag OR m.reference_tags @> ARRAY[me.id_tag] THEN 'reply'
            ELSE 'thread'
        END)::text AS relation
FROM messages m, me
WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = me.thread_key
       OR m.message_id = me.in_reply_to
       OR m.in_reply_to = me.message_id
       OR m.reference_ids @> ARRAY[me.message_id])
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[])))
  -- One row per message (#35): the copy with the lowest store id that has
  -- a location in the scope; store 0 needs no lookup.
  AND (m.store_id = 0 OR NOT EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]))))
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)
ORDER BY m.sort_at DESC, m.sha256 DESC
LIMIT @row_limit;

-- name: CountConversation :one
WITH me AS (
    SELECT x.sha256, x.message_id, x.in_reply_to, COALESCE(x.thread_id, x.thread_tag, x.sha256)::text AS thread_key
    -- One copy (#35): all copies of a hash have the same fields.
    FROM messages x WHERE x.sha256 = @sha256
    ORDER BY x.store_id LIMIT 1
)
SELECT count(*)::bigint
FROM messages m, me
WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = me.thread_key
       OR m.message_id = me.in_reply_to
       OR m.in_reply_to = me.message_id
       OR m.reference_ids @> ARRAY[me.message_id])
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[])))
  -- One row per message (#35): the copy with the lowest store id that has
  -- a location in the scope; store 0 needs no lookup.
  AND (m.store_id = 0 OR NOT EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]))))
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz);
