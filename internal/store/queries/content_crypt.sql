-- The switch of an account's content encryption and the job content_crypt
-- (#22, part 3a; migration 00054, internal/store/content_crypt.go).

-- name: LockAccountContent :one
-- The account FOR UPDATE, before anything else of a switch or of the end
-- of a run: it waits for the writers of the account's rows, which hold it
-- FOR KEY SHARE (lockAccountGroup, LockStoreAccounts, content_store_on),
-- and every writer after it reads the new state. The account alone: its
-- store is read after the lock wait in a second statement (StoreAccount),
-- which sees a store a switch committed meanwhile; a join here would read
-- the old store row or none (lockAccountGroup).
SELECT a.id, a.name, a.content_encryption, a.store_id
FROM accounts a
WHERE a.id = @id
FOR UPDATE;

-- name: SetContentEncryption :exec
UPDATE accounts SET content_encryption = @state WHERE id = @id;

-- name: EndContentCryptRun :execrows
-- Ends the open run of an account: superseded by a new switch, or done.
UPDATE content_crypt_runs SET finished_at = now(), outcome = @outcome::text, waiting = NULL, waiting_rows = 0
WHERE account_id = @account_id AND finished_at IS NULL;

-- name: StartContentCryptRun :exec
INSERT INTO content_crypt_runs (account_id, direction) VALUES (@account_id, @direction);

-- name: OpenContentCryptRun :one
SELECT * FROM content_crypt_runs WHERE account_id = @account_id AND finished_at IS NULL;

-- name: SetContentCryptTotal :exec
-- At the start of a walk: the rows it has to convert, on top of those the
-- run converted so far.
UPDATE content_crypt_runs SET rows_total = rows_done + @remaining::bigint
WHERE account_id = @account_id AND finished_at IS NULL;

-- name: AddContentCryptProgress :exec
UPDATE content_crypt_runs SET rows_done = rows_done + @done::bigint, moves = moves + @moves::bigint,
    rows_total = greatest(rows_total, rows_done + @done::bigint)
WHERE account_id = @account_id AND finished_at IS NULL;

-- name: SetContentCryptWaiting :exec
UPDATE content_crypt_runs SET waiting = sqlc.narg(waiting), waiting_rows = @waiting_rows::bigint
WHERE account_id = @account_id AND finished_at IS NULL;

-- name: ContentCryptRuns :many
-- The open runs, oldest first, with the account's and its owner's name and
-- the counters of the account's open separation, if any.
SELECT r.id, r.account_id, coalesce(a.name, '')::text AS account, coalesce(u.name, '')::text AS owner,
       r.direction, r.started_at, r.rows_total, r.rows_done, r.moves, r.waiting, r.waiting_rows,
       coalesce(p.skipped, 0)::bigint AS separation_skipped
FROM content_crypt_runs r
LEFT JOIN accounts a ON a.id = r.account_id
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN store_separations p ON p.to_store = a.store_id AND p.finished_at IS NULL
WHERE r.finished_at IS NULL
ORDER BY r.id;

-- name: ContentWrongRows :many
-- The next rows of an account store after @after, by the primary key's
-- hash, that are not in the form @seal asks for, or whose attachment texts
-- or envelopes are not: sealed under the content key @key_id (a row
-- sealed under another key is sealed again), or plaintext. With the size
-- of the content each converts, for the job's batch limit.
SELECT m.sha256::text AS sha256,
       (coalesce(octet_length(m.body_text), 0) + coalesce(octet_length(m.sealed_body), 0)
        + coalesce(octet_length(m.sealed_meta), 0) + coalesce(octet_length(m.subject), 0)
        + coalesce((SELECT sum(coalesce(octet_length(t.body_text), 0) + coalesce(octet_length(t.sealed), 0))
                    FROM attachment_texts t WHERE t.store_id = m.store_id AND t.message_sha256 = m.sha256), 0))::bigint AS bytes
FROM messages m
WHERE m.store_id = @store_id AND m.sha256 > @after::bpchar
  AND (CASE WHEN @seal::boolean THEN m.crypt_version <> 1 OR m.crypt_key_id IS DISTINCT FROM @key_id::smallint
            ELSE m.crypt_version <> 0 END
       OR EXISTS (SELECT 1 FROM attachment_texts t
                  WHERE t.store_id = m.store_id AND t.message_sha256 = m.sha256
                    AND CASE WHEN @seal::boolean THEN t.crypt_version <> 1 OR t.crypt_key_id IS DISTINCT FROM @key_id::smallint
                             ELSE t.crypt_version <> 0 END)
       OR EXISTS (SELECT 1 FROM message_locations l JOIN envelopes e ON e.location_id = l.id
                  WHERE l.store_id = m.store_id AND l.message_sha256 = m.sha256
                    AND CASE WHEN @seal::boolean THEN e.crypt_version <> 1 OR e.crypt_key_id IS DISTINCT FROM @key_id::smallint
                             ELSE e.crypt_version <> 0 END))
ORDER BY m.sha256
LIMIT @row_limit;

-- name: CountContentWrongRows :one
-- How many rows of an account store ContentWrongRows would return.
SELECT count(*)::bigint
FROM messages m
WHERE m.store_id = @store_id
  AND (CASE WHEN @seal::boolean THEN m.crypt_version <> 1 OR m.crypt_key_id IS DISTINCT FROM @key_id::smallint
            ELSE m.crypt_version <> 0 END
       OR EXISTS (SELECT 1 FROM attachment_texts t
                  WHERE t.store_id = m.store_id AND t.message_sha256 = m.sha256
                    AND CASE WHEN @seal::boolean THEN t.crypt_version <> 1 OR t.crypt_key_id IS DISTINCT FROM @key_id::smallint
                             ELSE t.crypt_version <> 0 END)
       OR EXISTS (SELECT 1 FROM message_locations l JOIN envelopes e ON e.location_id = l.id
                  WHERE l.store_id = m.store_id AND l.message_sha256 = m.sha256
                    AND CASE WHEN @seal::boolean THEN e.crypt_version <> 1 OR e.crypt_key_id IS DISTINCT FROM @key_id::smallint
                             ELSE e.crypt_version <> 0 END));

-- name: LockConvertLocations :exec
-- The locations on a batch's rows FOR SHARE, by id, before the rows (the
-- order a deletion and the attachment text writer take): an envelope
-- writer, a deletion and the attachment text flags wait.
SELECT l.id FROM message_locations l
WHERE l.store_id = @store_id AND l.message_sha256 = ANY (@shas::bpchar[])
ORDER BY l.id
FOR SHARE;

-- name: LockConvertRows :many
-- A batch's rows FOR UPDATE, by hash, with everything a conversion reads:
-- the writers of their attachment texts (FOR SHARE), reindex (FOR NO KEY
-- UPDATE) and the envelope writers (FOR SHARE) wait until it commits, and
-- then write the new form.
SELECT m.sha256::text AS sha256, m.index_version, m.crypt_version, m.crypt_key_id, m.message_id, m.subject, m.from_addr,
       m.body_text, m.to_addr, m.cc_addr, m.attachment_names, m.in_reply_to, m.reference_ids, m.thread_id,
       m.sealed_meta, m.sealed_body
FROM messages m
WHERE m.store_id = @store_id AND m.sha256 = ANY (@shas::bpchar[])
ORDER BY m.sha256
FOR UPDATE;

-- name: ConvertTexts :many
-- The attachment texts of a batch's rows, under their rows' locks.
SELECT t.message_sha256::text AS sha256, t.part_index, t.filename, t.status, t.body_text, t.crypt_version, t.crypt_key_id, t.sealed
FROM attachment_texts t
WHERE t.store_id = @store_id AND t.message_sha256 = ANY (@shas::bpchar[])
ORDER BY t.message_sha256, t.part_index;

-- name: ConvertEnvelopes :many
-- The envelopes of the locations on a batch's rows, under the locations'
-- locks.
SELECT l.message_sha256::text AS sha256, e.location_id, e.mail_from, e.rcpt_to, e.helo, e.crypt_version, e.crypt_key_id, e.sealed
FROM message_locations l
JOIN envelopes e ON e.location_id = l.id
WHERE l.store_id = @store_id AND l.message_sha256 = ANY (@shas::bpchar[])
ORDER BY l.id;

-- name: SealMessageRow :execrows
-- A row converted to the sealed form (or sealed again under the current
-- content key): every plaintext content column empty.
UPDATE messages
SET message_id = NULL, subject = NULL, from_addr = NULL, body_text = NULL, to_addr = NULL, cc_addr = NULL,
    attachment_names = NULL, in_reply_to = NULL, reference_ids = '{}', thread_id = NULL,
    crypt_version = 1, crypt_key_id = @crypt_key_id, sealed_meta = @sealed_meta, sealed_body = sqlc.narg(sealed_body),
    tokens = array_to_tsvector(@tokens::text[]), id_tag = sqlc.narg(id_tag), in_reply_to_tag = sqlc.narg(in_reply_to_tag),
    reference_tags = @reference_tags::text[], thread_tag = sqlc.narg(thread_tag)
WHERE store_id = @store_id AND sha256 = @sha256::bpchar;

-- name: UnsealMessageRow :execrows
-- A row converted back to the plaintext form, as InsertMessage writes it.
UPDATE messages
SET message_id = NULLIF(@message_id::text, ''), subject = NULLIF(@subject::text, ''), from_addr = NULLIF(@from_addr::text, ''),
    body_text = sqlc.narg(body_text), to_addr = NULLIF(@to_addr::text, ''), cc_addr = NULLIF(@cc_addr::text, ''),
    attachment_names = NULLIF(@attachment_names::text, ''), in_reply_to = NULLIF(@in_reply_to::text, ''),
    reference_ids = @reference_ids::text[], thread_id = NULLIF(@thread_id::text, ''),
    crypt_version = 0, crypt_key_id = NULL, sealed_meta = NULL, sealed_body = NULL, tokens = NULL,
    id_tag = NULL, in_reply_to_tag = NULL, reference_tags = NULL, thread_tag = NULL
WHERE store_id = @store_id AND sha256 = @sha256::bpchar;

-- name: SealAttachmentText :execrows
UPDATE attachment_texts
SET filename = '', body_text = NULL, crypt_version = 1, crypt_key_id = @crypt_key_id, sealed = @sealed,
    tokens = array_to_tsvector(@tokens::text[])
WHERE store_id = @store_id AND message_sha256 = @sha256::bpchar AND part_index = @part_index;

-- name: UnsealAttachmentText :execrows
UPDATE attachment_texts
SET filename = @filename, body_text = sqlc.narg(body_text), crypt_version = 0, crypt_key_id = NULL, sealed = NULL, tokens = NULL
WHERE store_id = @store_id AND message_sha256 = @sha256::bpchar AND part_index = @part_index;

-- name: StoreHasHoldings :one
SELECT EXISTS (SELECT 1 FROM store_holdings WHERE store_id = @store_id)::boolean;

-- name: ContentHoldingCounts :one
-- An account store's holdings by why they are left: rows of an active
-- store (the separation has not ended), and rows of retired stores that
-- another store holds too (the split).
SELECT count(*) FILTER (WHERE r.retired_at IS NULL)::bigint AS active,
       count(*) FILTER (WHERE r.retired_at IS NOT NULL AND EXISTS (
           SELECT 1 FROM store_holdings o WHERE o.row_store_id = h.row_store_id AND o.sha256 = h.sha256
             AND o.store_id <> h.store_id))::bigint AS shared,
       count(*)::bigint AS total
FROM store_holdings h
JOIN message_stores r ON r.id = h.row_store_id
WHERE h.store_id = @store_id;

-- name: ContentWrongMessages :one
-- Whether a row of an account store is not in the form of the account's
-- state (the end of a run checks each table on its own).
SELECT EXISTS (SELECT 1 FROM messages m WHERE m.store_id = @store_id
    AND CASE WHEN @seal::boolean THEN m.crypt_version <> 1 OR m.crypt_key_id IS DISTINCT FROM @key_id::smallint
             ELSE m.crypt_version <> 0 END)::boolean;

-- name: ContentWrongTexts :one
SELECT EXISTS (SELECT 1 FROM attachment_texts t WHERE t.store_id = @store_id
    AND CASE WHEN @seal::boolean THEN t.crypt_version <> 1 OR t.crypt_key_id IS DISTINCT FROM @key_id::smallint
             ELSE t.crypt_version <> 0 END)::boolean;

-- name: ContentWrongEnvelopes :one
-- The envelopes of the locations on the store's rows.
SELECT EXISTS (SELECT 1 FROM message_locations l JOIN envelopes e ON e.location_id = l.id
    WHERE l.store_id = @store_id
      AND CASE WHEN @seal::boolean THEN e.crypt_version <> 1 OR e.crypt_key_id IS DISTINCT FROM @key_id::smallint
               ELSE e.crypt_version <> 0 END)::boolean;

-- name: AccountContentState :one
-- An account's state and store, without a lock (the job's step).
SELECT a.name, a.content_encryption, a.store_id, coalesce(s.account_id = a.id, false)::boolean AS own_store
FROM accounts a JOIN message_stores s ON s.id = a.store_id
WHERE a.id = @id;

-- name: ContentAccountRows :one
-- The rows an account's store holds and the rows of other stores it holds,
-- for what ./archivum account encrypt off prints.
SELECT (SELECT count(*) FROM messages m WHERE m.store_id = @store_id)::bigint AS rows,
       (SELECT count(*) FROM messages m WHERE m.store_id = @store_id AND m.crypt_version > 0)::bigint AS sealed;

-- name: PlaintextMessagesInOn :many
-- Plaintext message rows in the stores of accounts whose content
-- encryption is on (verify, plaintext-content), after the key, at most
-- @row_limit.
SELECT m.store_id, m.sha256::text AS sha256
FROM messages m JOIN accounts a ON a.store_id = m.store_id
WHERE a.content_encryption = 'on' AND m.crypt_version = 0
  AND (m.store_id, m.sha256) > (@after_store::bigint, @after_sha::bpchar)
ORDER BY m.store_id, m.sha256
LIMIT @row_limit;

-- name: PlaintextTextsInOn :many
SELECT t.store_id, t.message_sha256::text AS sha256, t.part_index
FROM attachment_texts t JOIN accounts a ON a.store_id = t.store_id
WHERE a.content_encryption = 'on' AND t.crypt_version = 0
  AND (t.store_id, t.message_sha256, t.part_index) > (@after_store::bigint, @after_sha::bpchar, @after_part::integer)
ORDER BY t.store_id, t.message_sha256, t.part_index
LIMIT @row_limit;

-- name: PlaintextEnvelopesInOn :many
SELECT e.location_id, l.store_id, l.message_sha256::text AS sha256
FROM envelopes e JOIN message_locations l ON l.id = e.location_id JOIN accounts a ON a.store_id = l.store_id
WHERE a.content_encryption = 'on' AND e.crypt_version = 0 AND e.location_id > @after_location::bigint
ORDER BY e.location_id
LIMIT @row_limit;

-- name: SealedMessagesAfter :many
-- Sealed message rows after the key (store, sha), at most @row_limit, for
-- verify: their key ids and sealed values.
SELECT m.store_id, m.sha256::text AS sha256, m.crypt_key_id, m.sealed_meta, m.sealed_body
FROM messages m
WHERE m.crypt_version > 0 AND (m.store_id, m.sha256) > (@after_store::bigint, @after_sha::bpchar)
ORDER BY m.store_id, m.sha256
LIMIT @row_limit;

-- name: SealedTextsAfter :many
SELECT t.store_id, t.message_sha256::text AS sha256, t.part_index, t.crypt_key_id, t.sealed
FROM attachment_texts t
WHERE t.crypt_version > 0
  AND (t.store_id, t.message_sha256, t.part_index) > (@after_store::bigint, @after_sha::bpchar, @after_part::integer)
ORDER BY t.store_id, t.message_sha256, t.part_index
LIMIT @row_limit;

-- name: SealedEnvelopesAfter :many
SELECT e.location_id, l.store_id, l.message_sha256::text AS sha256, e.crypt_key_id, e.sealed
FROM envelopes e JOIN message_locations l ON l.id = e.location_id
WHERE e.crypt_version > 0 AND e.location_id > @after_location::bigint
ORDER BY e.location_id
LIMIT @row_limit;

-- name: ContentAccountsInRuns :many
-- The accounts among @account_ids whose content encryption changed form,
-- or may have, since @since: a run that was open at any time after it. A
-- legal hold's matching runs its plaintext pass again over them (#22,
-- part 3a), as a row of theirs may have been decrypted between its passes.
SELECT DISTINCT r.account_id FROM content_crypt_runs r
WHERE r.account_id = ANY (@account_ids::bigint[]) AND (r.finished_at IS NULL OR r.finished_at >= @since::timestamptz)
ORDER BY r.account_id;

-- name: PostgresLogSettings :one
-- The server's statement logging, for the warning of ./archivum status and of
-- ./archivum account encrypt NAME on.
SELECT current_setting('log_statement') AS log_statement,
       current_setting('log_min_duration_statement') AS log_min_duration_statement,
       current_setting('log_min_duration_sample') AS log_min_duration_sample,
       current_setting('log_statement_sample_rate') AS log_statement_sample_rate,
       current_setting('log_transaction_sample_rate') AS log_transaction_sample_rate,
       current_setting('log_parameter_max_length') AS log_parameter_max_length,
       current_setting('log_parameter_max_length_on_error') AS log_parameter_max_length_on_error;

-- name: CountContentCryptMove :exec
-- A legacy row moved into the account store @store_id, in the move's
-- transaction.
UPDATE content_crypt_runs SET moves = moves + 1
WHERE finished_at IS NULL AND account_id = (SELECT s.account_id FROM message_stores s WHERE s.id = @store_id);

-- name: ContentEncryptionInUse :one
-- Whether any account's content encryption is not off.
SELECT EXISTS (SELECT 1 FROM accounts WHERE content_encryption <> 'off')::boolean;

-- name: DatabaseNow :one
-- The database's clock, for a time compared with timestamps it set
-- (content_crypt_runs.finished_at).
SELECT clock_timestamp()::timestamptz AS now;
