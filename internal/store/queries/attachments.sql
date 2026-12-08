-- Attachment text for search (see 00033 and internal/archive/attachments.go).

-- name: AttachmentIndexVersion :one
-- The extraction state of a copy of a message: 0 when it has none.
SELECT coalesce((SELECT s.version FROM attachment_index_state s WHERE s.message_sha256 = @sha256 AND s.store_id = @store_id), 0)::smallint;

-- name: MarkAttachmentsIndexed :execrows
-- Records that a message is done at version, unless it is already: 0 rows
-- means another writer finished first (or the version is not newer), and
-- the caller drops its result. A message that is gone fails on the
-- foreign key.
INSERT INTO attachment_index_state AS s (store_id, message_sha256, version) VALUES (@store_id, @sha256, @version)
ON CONFLICT (message_sha256, store_id) DO UPDATE SET version = EXCLUDED.version
WHERE s.version < EXCLUDED.version;

-- name: DeleteAttachmentTexts :exec
-- The texts of an older version, before the new ones are written.
DELETE FROM attachment_texts WHERE message_sha256 = @sha256 AND store_id = @store_id;

-- name: InsertAttachmentText :exec
INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text)
VALUES (@store_id, @sha256, @part_index, @filename, @status, sqlc.narg(body_text));

-- name: InsertSealedAttachmentText :exec
-- A sealed attachment text (#22): file name and text in sealed, with the
-- keyed tokens; the row it belongs to is sealed (LockMessageForText).
INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text,
                              crypt_version, crypt_key_id, sealed, tokens)
VALUES (@store_id, @sha256, @part_index, '', @status, NULL, 1, @crypt_key_id, @sealed, array_to_tsvector(@tokens::text[]));

-- name: LockMessageForText :one
-- The form of the row whose attachment texts are written, FOR SHARE: a
-- conversion of the row (FOR UPDATE) either ends before, and its new form
-- is read here, or waits until the texts are written.
SELECT crypt_version FROM messages WHERE sha256 = @sha256 AND store_id = @store_id FOR SHARE;

-- name: ListAttachmentPending :many
-- Copies of messages with attachments that are not done at version,
-- newest first from the cursor (exclusive; the whole key, so that two
-- copies of a hash in two stores are both returned, #35): through
-- messages_attachment_sort_idx and the state's primary key. Copies with
-- an attachment_text job that is queued, running or failed are skipped:
-- they are either in the queue or wait for `jobs retry`. The job's key
-- names the copy (message_job_key).
SELECT m.sha256::text AS sha256, m.store_id, m.sort_at
FROM messages m
WHERE m.has_attachment
  AND (sqlc.narg(after_sort_at)::timestamptz IS NULL
       OR (m.sort_at, m.sha256, m.store_id) < (sqlc.narg(after_sort_at)::timestamptz, sqlc.narg(after_sha)::text, sqlc.narg(after_store)::bigint))
  AND NOT EXISTS (
      SELECT 1 FROM attachment_index_state s
      WHERE s.message_sha256 = m.sha256 AND s.store_id = m.store_id AND s.version >= @version::smallint)
  AND NOT EXISTS (
      SELECT 1 FROM jobs j
      WHERE j.kind = 'attachment_text' AND j.key = message_job_key(m.store_id, m.sha256) AND j.state IN ('queued', 'running', 'failed'))
ORDER BY m.sort_at DESC, m.sha256 DESC, m.store_id DESC
LIMIT @row_limit;

-- name: CountAttachmentPending :one
-- Messages with attachments that are not done at version, including those
-- whose job is queued or running (not failed ones).
SELECT count(*)::bigint
FROM messages m
WHERE m.has_attachment
  AND NOT EXISTS (
      SELECT 1 FROM attachment_index_state s
      WHERE s.message_sha256 = m.sha256 AND s.store_id = m.store_id AND s.version >= @version::smallint)
  AND NOT EXISTS (
      SELECT 1 FROM jobs j
      WHERE j.kind = 'attachment_text' AND j.key = message_job_key(m.store_id, m.sha256) AND j.state = 'failed');

-- name: AttachmentMatches :many
-- Messages with an attachment whose text matches the query, found in one
-- of the scope's accounts through a location of the same copy (#35) that
-- shows it, up to row_limit; uses attachment_texts_search_idx, and for
-- sealed texts (#22) attachment_texts_tokens_idx.
SELECT DISTINCT a.message_sha256::text
FROM attachment_texts a
-- Only rows with text: an empty one would match any negation (-draft). A
-- sealed text has text only with status ok or truncated, and matches by
-- the query's tokens under its content key, as in the filters of
-- search.sql.
WHERE (a.crypt_version = 0 AND a.body_text IS NOT NULL
       AND a.search @@ (websearch_to_tsquery('simple', @query::text) ||
                        websearch_to_tsquery('german', @query::text) ||
                        websearch_to_tsquery('english', @query::text))
       OR a.crypt_version > 0 AND a.status IN ('ok', 'truncated')
       AND a.tokens @@ sqlc.narg(query_tokens)::text::tsquery
       AND a.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], a.crypt_key_id)]::tsquery)
  -- Only through a location of the scope that shows the message's
  -- attachment text (attachment_text_ok, #539).
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = a.message_sha256 AND l.store_id = a.store_id AND l.attachment_text_ok
        AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[])))
  -- The scope's period (#393), checked only when it has one.
  AND (sqlc.narg(scope_after)::timestamptz IS NULL AND sqlc.narg(scope_before)::timestamptz IS NULL
       OR EXISTS (SELECT 1 FROM messages pm WHERE pm.sha256 = a.message_sha256 AND pm.store_id = a.store_id
                    AND (sqlc.narg(scope_after)::timestamptz IS NULL OR pm.sort_at >= sqlc.narg(scope_after)::timestamptz)
                    AND (sqlc.narg(scope_before)::timestamptz IS NULL OR pm.sort_at < sqlc.narg(scope_before)::timestamptz)))
LIMIT @row_limit;

-- name: AttachmentSnippets :many
-- For listed messages that matched by an attachment only: the matching
-- attachment with the lowest part index, and a snippet of its text marked
-- like the body snippets of SearchMessages. Only attachments of a copy
-- (#35) found in one of the scope's accounts through a location of that
-- copy that shows it. Each hash is looked up on its own through the
-- primary key, and the snippet is made for one attachment per message. A
-- sealed text (#22) comes with its sealed value instead: Go opens it and
-- makes the snippet (Headlines) and the file name from it.
SELECT s.sha::text AS sha256, a.part_index, a.filename,
       (CASE WHEN a.crypt_version = 0 THEN
            ts_headline('german', a.body_text,
                websearch_to_tsquery('simple', @query::text) ||
                websearch_to_tsquery('german', @query::text) ||
                websearch_to_tsquery('english', @query::text),
                'MaxFragments=1, MaxWords=30, MinWords=12, StartSel=' || chr(57344) || ', StopSel=' || chr(57345))
        ELSE '' END)::text AS snippet,
       a.store_id, a.crypt_version, a.sealed
FROM unnest(@shas::bpchar[]) AS s (sha)
CROSS JOIN LATERAL (
    SELECT ax.part_index, ax.filename, ax.body_text, ax.store_id, ax.crypt_version, ax.sealed
    FROM attachment_texts ax
    WHERE ax.message_sha256 = s.sha
      -- Only rows with text, as in AttachmentMatches.
      AND (ax.crypt_version = 0 AND ax.body_text IS NOT NULL
           AND ax.search @@ (websearch_to_tsquery('simple', @query::text) ||
                             websearch_to_tsquery('german', @query::text) ||
                             websearch_to_tsquery('english', @query::text))
           OR ax.crypt_version > 0 AND ax.status IN ('ok', 'truncated')
           AND ax.tokens @@ sqlc.narg(query_tokens)::text::tsquery
           AND ax.tokens @@ (sqlc.narg(query_key_tokens)::text[])[array_position(sqlc.narg(token_keys)::smallint[], ax.crypt_key_id)]::tsquery)
      -- Only through a location of the scope that shows this copy's
      -- attachment text (attachment_text_ok, #539).
      AND EXISTS (
          SELECT 1 FROM message_locations l
          JOIN folders f ON f.id = l.folder_id
          WHERE l.message_sha256 = ax.message_sha256 AND l.store_id = ax.store_id AND l.attachment_text_ok
            AND f.account_id = ANY (@accounts::bigint[])
            AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[])))
    ORDER BY ax.part_index, ax.store_id
    LIMIT 1) a
WHERE true
  -- The scope's period (#393), checked only when it has one.
  AND (sqlc.narg(scope_after)::timestamptz IS NULL AND sqlc.narg(scope_before)::timestamptz IS NULL
       OR EXISTS (SELECT 1 FROM messages pm WHERE pm.sha256 = s.sha
                    AND (sqlc.narg(scope_after)::timestamptz IS NULL OR pm.sort_at >= sqlc.narg(scope_after)::timestamptz)
                    AND (sqlc.narg(scope_before)::timestamptz IS NULL OR pm.sort_at < sqlc.narg(scope_before)::timestamptz)))
ORDER BY 1;

-- name: CountFailedJobsWithCode :one
-- Failed jobs of a kind whose last error is code.
SELECT count(*)::bigint FROM jobs WHERE kind = @kind AND state = 'failed' AND last_error = @code::text;

-- name: MessagesWithAttachment :many
-- The copies of a batch whose message row exists, and whether it has an
-- attachment: through the primary key. stores[i] is the store of
-- shas[i] (#35: a batch can write into its store and through holdings).
SELECT m.sha256::text AS sha256, m.has_attachment
FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
JOIN messages m ON m.sha256 = k.sha AND m.store_id = k.store_id;

-- name: GroupAttachmentTextOK :many
-- The hashes of a batch of which the customer group (0: the accounts
-- without an owner) holds a location in the store that shows the
-- attachment text of that store's copy
-- (attachment_text_ok), in any of its accounts, the saving one included
-- (#539, part 2). GroupHasLocations (part 1) with the flag, in the shape
-- of GroupHeldMessages: driven from the group's
-- own folders, one probe of message_locations_folder_sha_idx per folder
-- and hash, so the cost depends only on the group's folders and the batch,
-- never on how many accounts of other groups hold the same bytes. LIMIT 1
-- is the fence that keeps each probe a subquery of its own, so the planner
-- cannot flatten the probes into a lookup by hash
-- (message_locations_sha_idx); TestGroupAttachmentTextOKPlan checks the
-- custom and the generic plan and fails without it. OFFSET 0 keeps the
-- folder list from being merged into the probes.
SELECT DISTINCT s.sha::text AS sha256
FROM (SELECT ks.store_id, kh.sha FROM unnest(@stores::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest(@shas::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS s
CROSS JOIN (
    SELECT f.id FROM folders f
    JOIN accounts a ON a.id = f.account_id
    LEFT JOIN users o ON o.id = a.owner_id
    WHERE coalesce(o.group_id, 0) = @group_id::bigint
    OFFSET 0
) gf
JOIN LATERAL (
    SELECT 1 FROM message_locations ml
    WHERE ml.folder_id = gf.id AND ml.message_sha256 = s.sha AND ml.store_id = s.store_id AND ml.attachment_text_ok
    LIMIT 1
) ok ON true;

-- name: AttachmentTextNeeded :many
-- The locations of a copy of a message that do not show its attachment
-- text yet, through message_locations_attachment_pending_idx.
SELECT l.id FROM message_locations l
WHERE l.message_sha256 = @sha256 AND l.store_id = @store_id AND NOT l.attachment_text_ok
ORDER BY l.id;

-- name: SetAttachmentTextOK :execrows
-- The locations an extraction started after (needed) show the text from
-- now on; locations deleted meanwhile are left out. Locked in id order,
-- before the message's state row, as a deletion locks them before the
-- message.
UPDATE message_locations l SET attachment_text_ok = true
WHERE l.id IN (
    SELECT x.id FROM message_locations x
    WHERE x.id = ANY (@ids::bigint[]) AND NOT x.attachment_text_ok
    ORDER BY x.id
    FOR UPDATE OF x);

-- name: AttachmentTextSearchable :one
-- Whether a copy of a message has stored attachment text that a search
-- can match: a plaintext text, or a sealed one (#22) of a status that
-- holds text (its body_text is NULL; the text is in sealed).
SELECT EXISTS (SELECT 1 FROM attachment_texts a
               WHERE a.message_sha256 = @sha256 AND a.store_id = @store_id
                 AND (a.body_text IS NOT NULL OR a.crypt_version > 0 AND a.status IN ('ok', 'truncated')));

-- name: RepairAttachmentTextNoAttachment :execrows
-- The repair, first step: locations that do not show the attachment text
-- of a message without attachments (as a process before 1.6.0 writes
-- them) show it, since there is nothing to show; up to row_limit, through
-- message_locations_attachment_pending_idx.
UPDATE message_locations l SET attachment_text_ok = true
WHERE l.id IN (
    SELECT x.id FROM message_locations x
    JOIN messages m ON m.sha256 = x.message_sha256 AND m.store_id = x.store_id
    WHERE NOT x.attachment_text_ok AND NOT m.has_attachment
    ORDER BY x.id
    LIMIT @row_limit
    FOR UPDATE OF x SKIP LOCKED);

-- name: ListAttachmentTextRepair :many
-- The repair, second step: messages done at version with a location that
-- does not show their attachment text and no attachment_text job that is
-- queued, running or failed: the invariant is broken for them (a location
-- inserted or a job ended by a process before 1.6.0, or a done job that
-- was removed). Per copy (#35), in key order after the cursor (exclusive;
-- the whole key, so that two copies of a hash are both returned), through
-- message_locations_attachment_pending_idx. Messages that are not done
-- are the backfill's.
SELECT DISTINCT l.message_sha256, l.store_id
FROM message_locations l
WHERE NOT l.attachment_text_ok
  AND (l.message_sha256, l.store_id) > (@after::bpchar, @after_store::bigint)
  AND EXISTS (
      SELECT 1 FROM attachment_index_state s
      WHERE s.message_sha256 = l.message_sha256 AND s.store_id = l.store_id AND s.version >= @version::smallint)
  AND NOT EXISTS (
      SELECT 1 FROM jobs j
      WHERE j.kind = 'attachment_text' AND j.key = message_job_key(l.store_id, l.message_sha256) AND j.state IN ('queued', 'running', 'failed'))
ORDER BY l.message_sha256, l.store_id
LIMIT @row_limit;
