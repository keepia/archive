-- name: LockRetentionChanges :exec
-- Serializes changes to rules and holds with each other, and later with
-- the batches of a deletion run, until the transaction ends.
SELECT pg_advisory_xact_lock(@class::int, 1);

-- name: CheckTimeZone :exec
-- Fails for a time zone PostgreSQL does not know.
SELECT now() AT TIME ZONE @time_zone::text;

-- name: InsertRetentionRule :one
INSERT INTO retention_rules (account_id, folder, years, time_zone, note, created_by)
VALUES (@account_id, sqlc.narg(folder), @years, @time_zone, @note, sqlc.narg(created_by))
RETURNING id, created_at;

-- name: ListRetentionRules :many
-- With the customer group of the account (its owner's, #470).
SELECT r.id, r.account_id, a.name AS account, a.kind AS account_kind, (a.removed_at IS NOT NULL)::boolean AS account_removed,
       u.name AS owner, r.folder, r.years, r.time_zone, r.note, r.created_at, cu.name AS created_by,
       g.id AS group_id, g.name AS group_name
FROM retention_rules r
JOIN accounts a ON a.id = r.account_id
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN customer_groups g ON g.id = u.group_id
LEFT JOIN users cu ON cu.id = r.created_by
ORDER BY u.name NULLS FIRST, a.name, r.folder NULLS FIRST;

-- name: DeleteRetentionRule :one
DELETE FROM retention_rules WHERE id = @id
RETURNING account_id, folder, years, time_zone;

-- name: InsertLegalHold :one
INSERT INTO legal_holds (name, reason, owner_id, account_id, group_id, filter, period_start, period_end, created_by)
VALUES (@name, @reason, sqlc.narg(owner_id), sqlc.narg(account_id), sqlc.narg(group_id), sqlc.narg(filter),
        sqlc.narg(period_start), sqlc.narg(period_end), sqlc.narg(created_by))
RETURNING id, created_at;

-- name: ListLegalHolds :many
-- group_id is the group the hold names (#470); covered_group_id the group
-- whose mail it covers: that one, or the group of its user or of its
-- account's owner. NULL: every group. With count_for, matched is counted
-- only for the holds of that user (the hold names them, or names no user
-- and one of their accounts) and is 0 for the others (#538): the
-- subquery runs only for them, so the list's time does not depend on how
-- much other holds' filters matched.
SELECT h.id, h.name, h.reason, h.owner_id, ou.name AS owner, h.account_id, a.name AS account, au.name AS account_owner,
       a.owner_id AS account_owner_id,
       h.filter, h.period_start, h.period_end, h.matched_at, h.created_at, cu.name AS created_by,
       h.released_at, ru.name AS released_by, h.release_note,
       CASE WHEN sqlc.narg(count_for)::bigint IS NULL OR h.owner_id = sqlc.narg(count_for)::bigint
                 OR (h.owner_id IS NULL AND a.owner_id = sqlc.narg(count_for)::bigint)
            THEN (SELECT count(*) FROM legal_hold_messages hm WHERE hm.hold_id = h.id) ELSE 0 END::bigint AS matched,
       h.group_id, hg.name AS group_name, cg.id AS covered_group_id, cg.name AS covered_group_name
FROM legal_holds h
LEFT JOIN users ou ON ou.id = h.owner_id
LEFT JOIN accounts a ON a.id = h.account_id
LEFT JOIN users au ON au.id = a.owner_id
LEFT JOIN customer_groups hg ON hg.id = h.group_id
LEFT JOIN customer_groups cg ON cg.id = coalesce(h.group_id, ou.group_id, au.group_id)
LEFT JOIN users cu ON cu.id = h.created_by
LEFT JOIN users ru ON ru.id = h.released_by
WHERE @released::boolean OR h.released_at IS NULL
ORDER BY h.id;

-- name: ActiveFilterHolds :many
-- The active holds whose filter is matched by search, with the owner of
-- their account and the group they name; with id, only that hold (#538).
SELECT h.id, h.owner_id, h.account_id, a.name AS account, a.owner_id AS account_owner, h.group_id, h.filter
FROM legal_holds h
LEFT JOIN accounts a ON a.id = h.account_id
WHERE h.released_at IS NULL AND h.filter IS NOT NULL
  AND (sqlc.narg(id)::bigint IS NULL OR h.id = sqlc.narg(id)::bigint)
ORDER BY h.id;

-- name: HoldAddEntry :one
-- The audit entry of a hold's creation (#538). It is written in the
-- hold's transaction, so its at is the hold's created_at: the lookup reads
-- one partition through the primary key, never the whole log.
SELECT actor, user_name FROM audit_log
WHERE at = @at::timestamptz AND action = 'hold.add' AND details->>'hold_id' = (@hold_id::bigint)::text
ORDER BY id
LIMIT 1;

-- name: AddLegalHoldMessages :execrows
-- Only while the hold is active.
INSERT INTO legal_hold_messages (hold_id, message_sha256)
SELECT @hold_id::bigint, s FROM unnest(@shas::text[]) s
WHERE EXISTS (SELECT 1 FROM legal_holds WHERE id = @hold_id::bigint AND released_at IS NULL)
ON CONFLICT DO NOTHING;

-- name: CountLegalHoldMessages :one
-- The messages one hold's filter matched so far.
SELECT count(*)::bigint FROM legal_hold_messages WHERE hold_id = @hold_id::bigint;

-- name: SetLegalHoldMatched :exec
UPDATE legal_holds SET matched_at = @matched_at::timestamptz WHERE id = @id AND released_at IS NULL;

-- name: ReleaseLegalHold :one
UPDATE legal_holds SET released_at = now(), released_by = sqlc.narg(released_by), release_note = @note::text
WHERE id = @id AND released_at IS NULL
RETURNING name, owner_id, account_id, group_id;

-- name: LegalHoldExists :one
SELECT EXISTS (SELECT 1 FROM legal_holds WHERE id = @id);

-- name: ActiveHoldsOnOwner :many
-- Active holds that cover the account now, through its owner or the
-- owner's customer group (#470), and would not once it belongs to the new
-- owner in the new group: moving it would release its mail from them.
-- The other conditions (period, filter) do not change with the owner.
SELECT id FROM legal_holds
WHERE released_at IS NULL
  AND (account_id IS NULL OR account_id = @account_id::bigint)
  AND (owner_id IS NULL OR owner_id = @owner_id::bigint)
  AND (group_id IS NULL OR group_id = @group_id::bigint)
  AND NOT ((owner_id IS NULL OR owner_id = @new_owner_id::bigint)
           AND (group_id IS NULL OR group_id = @new_group_id::bigint))
ORDER BY id;

-- name: ActiveGroupHoldsOnUser :many
-- Active holds naming the user's group that cover one of the accounts the
-- user owns: moving the user to another group would release that mail
-- (#470). A user without accounts releases nothing.
SELECT h.id FROM legal_holds h
WHERE h.released_at IS NULL AND h.group_id = @group_id::bigint
  AND (h.owner_id IS NULL OR h.owner_id = @owner_id::bigint)
  AND EXISTS (SELECT 1 FROM accounts a
              WHERE a.owner_id = @owner_id::bigint AND (h.account_id IS NULL OR h.account_id = a.id))
ORDER BY h.id;

-- name: HoldsNamingUser :many
SELECT id FROM legal_holds WHERE owner_id = @owner_id::bigint ORDER BY id;

-- name: HoldsNamingAccount :many
SELECT id FROM legal_holds WHERE account_id = @account_id::bigint ORDER BY id;

-- name: RetentionCounts :one
SELECT (SELECT count(*) FROM retention_rules)::bigint AS rules,
       (SELECT count(*) FROM legal_holds WHERE released_at IS NULL)::bigint AS active_holds;

-- name: ListRetentionAccounts :many
-- Every account with its owner, its owner's group and its folders, for
-- choosing a rule's or a hold's account.
SELECT a.id, a.name, a.kind, (a.removed_at IS NOT NULL)::boolean AS removed, u.name AS owner,
       coalesce((SELECT array_agg(f.name ORDER BY f.name) FROM folders f WHERE f.account_id = a.id), '{}')::text[] AS folders,
       g.id AS group_id, g.name AS group_name
FROM accounts a
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN customer_groups g ON g.id = u.group_id
ORDER BY u.name NULLS FIRST, a.name;

-- name: LegalHoldScope :one
-- Whom a hold names, which decides the class of its audit entries (#470).
SELECT owner_id, account_id, group_id FROM legal_holds WHERE id = @id;

-- name: LockAccountOwnerShare :one
-- The account's owner, the row locked FOR SHARE: no move of the account
-- commits until the transaction ends.
SELECT owner_id FROM accounts WHERE id = @id FOR SHARE;

-- name: SealedHoldStores :many
-- The account stores of the accounts among @accounts whose content
-- encryption is not off (#22): the stores a legal hold's sealed pass
-- walks, since sealed rows live only there.
SELECT s.id AS store_id, s.account_id::bigint AS account_id
FROM message_stores s
JOIN accounts a ON a.id = s.account_id
WHERE s.account_id = ANY (@account_ids::bigint[]) AND a.content_encryption <> 'off'
ORDER BY s.id;

-- name: SealedHoldBatch :many
-- The next @row_limit sealed rows of an account store after @after, by
-- the primary key: their sealed_meta, which Go opens (never sealed_body
-- or attachment texts), and whether one of their attachment texts is
-- sealed under a content key not among @keys, which the token arms could
-- not match: the pass then fails rather than holding less.
SELECT m.sha256::text AS sha256, m.sealed_meta,
       EXISTS (SELECT 1 FROM attachment_texts ax
               WHERE ax.message_sha256 = m.sha256 AND ax.store_id = m.store_id AND ax.crypt_version > 0
                 AND NOT (ax.crypt_key_id = ANY (@keys::smallint[])))::boolean AS foreign_texts
FROM messages m
WHERE m.store_id = @store_id AND m.crypt_version > 0 AND m.sha256 > @after::bpchar
ORDER BY m.sha256
LIMIT @row_limit;

-- name: SealedHoldHits :many
-- The sealed rows of the account stores @store_ids whose tokens under the
-- content key @key_id match @query, the full text of a hold's q without a
-- negation (#22): the message's own tokens, or those of a sealed
-- attachment text with text that a location of the store's account shows
-- (attachment_text_ok), as MatchSealedHolds' token arms would match them.
-- One lookup of messages_tokens_idx and attachment_texts_tokens_idx per
-- hold and key for the whole pass, so the pass never reads a row's tokens
-- for such a query: a query over tokens without weights or phrases needs
-- no recheck. It runs after LocalTokenLookup, and the key and store
-- conditions are written as expressions (+ 0), since the planner, which
-- cannot estimate a token's frequency well, would otherwise walk
-- messages_crypt_key_idx and read every row's tokens (about 8 times as
-- slow for a word in every message, measured). A message can come twice.
SELECT m.store_id, decode(m.sha256, 'hex')::bytea AS sha
FROM messages m
WHERE m.crypt_version > 0 AND m.tokens @@ CAST(@query::text AS tsquery) AND m.crypt_key_id + 0 = @key_id::smallint
  AND m.store_id + 0 = ANY (@store_ids::bigint[])
UNION ALL
SELECT ax.store_id, decode(ax.message_sha256, 'hex')::bytea
FROM attachment_texts ax
JOIN message_stores s ON s.id = ax.store_id
WHERE ax.crypt_version > 0 AND ax.tokens @@ CAST(@query::text AS tsquery) AND ax.crypt_key_id + 0 = @key_id::smallint
  AND ax.status IN ('ok', 'truncated') AND ax.store_id + 0 = ANY (@store_ids::bigint[])
  AND EXISTS (
      SELECT 1 FROM message_locations al
      JOIN folders af ON af.id = al.folder_id
      WHERE al.message_sha256 = ax.message_sha256 AND al.store_id = ax.store_id AND al.attachment_text_ok
        AND af.account_id = s.account_id);

-- name: MatchSealedHolds :many
-- Which rows of one batch of an account store each filter hold matches
-- (#22). The batch is the rows of SealedHoldBatch, their keys in
-- (after, upto]; their decrypted subject, From, To and Cc (joined as the
-- plaintext arm joins them) and attachment names come as arrays, read
-- with ROWS FROM (which walks each array once and gives the planner its
-- length). Each hold is one element of the hold arrays, with its patterns
-- as the plaintext search builds them ('' for a condition it does not
-- have). Go passes only holds whose scope (its owners' own accounts) holds
-- the store's account @account_id, whose locations are the only ones of
-- the store's rows; a row counts only with a location of that account.
-- The infix conditions run as the plaintext arms do, with ILIKE. The full
-- text of q: for a q without a negation, the rows SealedHoldHits found
-- (hits: hold and row); otherwise on the tokens (ft: per hold and content
-- key, kind 0 matches nothing, 1 everything, 2 the query; per_row marks
-- the holds with ft rows), of the row and
-- of its sealed attachment texts with text shown by a location of the
-- account (attachment_text_ok), each under its own content key. Rows,
-- locations and attachment texts are read by key ranges, and tokens only
-- for a negated q, of the rows the cheaper conditions leave. Envelopes are
-- never read.
WITH x AS (
    SELECT * FROM ROWS FROM (unnest(@shas::bpchar[]), unnest(@subjects::text[]), unnest(@froms::text[]),
                             unnest(@recipients::text[]), unnest(@attachment_names::text[]))
        AS x (sha, subject, from_addr, recipients, attachment_names)
), located AS MATERIALIZED (
    -- One range of message_locations_folder_sha_idx per folder of the
    -- account.
    SELECT DISTINCT l.message_sha256 AS sha
    FROM folders f
    JOIN message_locations l ON l.folder_id = f.id
    WHERE f.account_id = @account_id AND l.store_id = @store_id
      AND l.message_sha256 > @after::bpchar AND l.message_sha256 <= @upto::bpchar
), r AS MATERIALIZED (
    -- The batch's rows with a location of the account, read once for all
    -- holds: by the batch's key range of the primary key, crypt_version as
    -- an expression, so that the planner does not walk the whole store
    -- through a partial index on crypt_version > 0 for every batch.
    SELECT x.sha, x.subject, x.from_addr, x.recipients, x.attachment_names, m.has_attachment, m.crypt_key_id, m.tokens
    FROM messages m
    JOIN x ON x.sha = m.sha256
    JOIN located ON located.sha = m.sha256
    WHERE m.store_id = @store_id AND m.crypt_version + 0 > 0
      AND m.sha256 > @after::bpchar AND m.sha256 <= @upto::bpchar
), texts AS MATERIALIZED (
    SELECT ax.message_sha256 AS sha, ax.crypt_key_id AS key, ax.tokens
    FROM attachment_texts ax
    WHERE ax.store_id = @store_id AND ax.crypt_version > 0 AND ax.status IN ('ok', 'truncated')
      AND ax.message_sha256 > @after::bpchar AND ax.message_sha256 <= @upto::bpchar
      AND EXISTS (
          SELECT 1 FROM message_locations al
          JOIN folders af ON af.id = al.folder_id
          WHERE al.message_sha256 = ax.message_sha256 AND al.store_id = ax.store_id AND al.attachment_text_ok
            AND af.account_id = @account_id)
), h AS (
    SELECT * FROM ROWS FROM (unnest(@hold_ids::bigint[]), unnest(@patterns::text[]), unnest(@from_patterns::text[]),
                             unnest(@to_patterns::text[]), unnest(@attachment_patterns::text[]), unnest(@has_attachment::boolean[]),
                             unnest(@per_row::boolean[]))
        AS h (id, pattern, from_pattern, to_pattern, attachment_pattern, has_attachment, per_row)
), ft AS MATERIALIZED (
    SELECT t.hold, t.key, t.kind, (CASE WHEN t.kind = 2 THEN t.query::tsquery END) AS query
    FROM ROWS FROM (unnest(@ft_holds::bigint[]), unnest(@ft_keys::smallint[]), unnest(@ft_kinds::smallint[]), unnest(@ft_queries::text[]))
        AS t (hold, key, kind, query)
), hits AS MATERIALIZED (
    SELECT * FROM ROWS FROM (unnest(@hit_holds::bigint[]), unnest(@hit_shas::bpchar[])) AS t (hold, sha)
)
SELECT DISTINCT h.id::bigint AS hold_id, r.sha::text AS sha256
FROM r
CROSS JOIN h
WHERE (h.from_pattern = '' OR r.from_addr ILIKE h.from_pattern)
  AND (h.to_pattern = '' OR r.recipients ILIKE h.to_pattern)
  AND (h.attachment_pattern = '' OR r.attachment_names ILIKE h.attachment_pattern)
  AND (NOT h.has_attachment OR r.has_attachment)
  AND (h.pattern = ''
       OR r.subject ILIKE h.pattern
       OR r.from_addr ILIKE h.pattern
       -- A hashed subplan: one lookup per row and hold.
       OR (h.id, r.sha) IN (SELECT hits.hold, hits.sha FROM hits)
       -- Only for a hold with ft rows (per_row).
       OR h.per_row AND EXISTS (SELECT 1 FROM ft
                                WHERE ft.hold = h.id AND ft.key = r.crypt_key_id
                                  AND (ft.kind = 1 OR ft.kind = 2 AND r.tokens @@ ft.query))
       OR h.per_row AND EXISTS (SELECT 1 FROM texts JOIN ft ON ft.key = texts.key
                                WHERE texts.sha = r.sha AND ft.hold = h.id
                                  AND (ft.kind = 1 OR ft.kind = 2 AND texts.tokens @@ ft.query)))
ORDER BY 1, 2;

-- name: LocalTokenLookup :exec
-- For the rest of the transaction, SealedHoldHits' plan: no JIT, no
-- sequential or plain index scan (so the bitmap scan of the GIN indexes
-- remains), and room for an exact bitmap of a word in a million rows.
SELECT set_config('jit', 'off', true), set_config('enable_seqscan', 'off', true),
       set_config('enable_indexscan', 'off', true), set_config('work_mem', '32MB', true);

-- name: LocalMatchPlan :exec
-- For the rest of the transaction, no JIT compilation: MatchSealedHolds'
-- estimate grows with the holds of a pass, and compiling it for each batch
-- costs more than the batch (about 250 ms, measured). And a plan for each
-- batch's values: a generic plan of the prepared statement, which pgx
-- caches, walked the whole store for every batch (measured).
SELECT set_config('jit', 'off', true), set_config('plan_cache_mode', 'force_custom_plan', true);

-- name: ClearLegalHoldUser :exec
-- Clears the rows that name the user twice, before the user is deleted
-- (store.DeleteUser). Those that name them once are left to the foreign key.
UPDATE legal_holds SET created_by = NULL, released_by = NULL
WHERE created_by = @user_id::bigint AND released_by = @user_id::bigint;
