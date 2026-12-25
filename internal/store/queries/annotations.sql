-- Users' own tags and notes (00061, pklnx/archivum#269; store/annotations.go).
-- Every query has the user's ID, and only these queries name the table
-- (TestAnnotationsOnlyHere).

-- name: VisibleHashes :many
-- Which of the hashes a viewer sees now: those with a location that the
-- scope opens. A ViewerScope has no period, and the check of it is then
-- skipped; it is here so that no scope with one finds more than it opens.
--
-- One index scan over the scope's folders and the hashes, as OfflineFiles
-- (pklnx/archivum#262), and like it only after LocalHashLookup. The folder
-- list only leaves out folders that are not granted; the scope predicate
-- decides.
WITH l AS MATERIALIZED (
    SELECT pl.id, pl.folder_id, pl.message_sha256, pl.store_id
    FROM message_locations pl
    WHERE pl.folder_id = ANY (ARRAY(SELECT pf.id FROM folders pf
          WHERE pf.account_id = ANY (@accounts::bigint[])
            AND (pf.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR pf.id = ANY (@scope_folders::bigint[]) OR pf.account_id = ANY (@scope_address_accounts::bigint[]))))
      AND pl.message_sha256 = ANY (ARRAY(SELECT unnest(@hashes::bpchar[])))
    ORDER BY pl.folder_id, pl.message_sha256)
SELECT DISTINCT l.message_sha256::text AS sha256
FROM l
JOIN folders f ON f.id = l.folder_id
WHERE f.account_id = ANY (@accounts::bigint[])
  AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))
  AND (sqlc.narg(scope_after)::timestamptz IS NULL AND sqlc.narg(scope_before)::timestamptz IS NULL
       OR EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = l.message_sha256 AND m.store_id = l.store_id
                    AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
                    AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)));

-- name: AnnotationKeys :many
-- The user's next entries by hash, without their content.
SELECT a.sha256::text AS sha256, a.version, a.size FROM message_annotations a
WHERE a.user_id = @user_id AND a.sha256 > @after::bpchar
ORDER BY a.sha256
LIMIT @row_limit;

-- name: AnnotationsOf :many
SELECT a.sha256::text AS sha256, a.version, a.note_version, a.changed_at, a.crypt_version, a.tags, a.note, a.sealed FROM message_annotations a
WHERE a.user_id = @user_id AND a.sha256 = ANY (@hashes::bpchar[])
ORDER BY a.sha256;

-- name: LockAnnotations :many
-- AnnotationsOf for a change: locked in the order of the hash, as the
-- sweep locks them.
SELECT a.sha256::text AS sha256, a.version, a.note_version, a.changed_at, a.crypt_version, a.tags, a.note, a.sealed FROM message_annotations a
WHERE a.user_id = @user_id AND a.sha256 = ANY (@hashes::bpchar[])
ORDER BY a.sha256
FOR UPDATE;

-- name: TryAnnotationTurn :one
-- One change of a user's entries at a time, until the transaction ends.
SELECT pg_try_advisory_xact_lock(@class::int, @user_id::int)::boolean;

-- name: AnnotationTotals :one
SELECT count(*) AS messages, coalesce(sum(size), 0)::bigint AS bytes FROM message_annotations WHERE user_id = @user_id;

-- name: SaveAnnotation :one
-- The entry in one form: tags and note, or sealed with its key. has_note:
-- there is a note, also in a sealed entry. note_changed: it gets a new
-- version; otherwise it keeps its own.
INSERT INTO message_annotations AS a (user_id, sha256, version, note_version, size, crypt_version, crypt_key_id, tags, note, sealed)
VALUES (@user_id, @sha256, gen_random_uuid(), CASE WHEN @has_note::boolean THEN gen_random_uuid() END,
        @size, CASE WHEN sqlc.narg(sealed)::bytea IS NULL THEN 0 ELSE 1 END, sqlc.narg(key_id)::smallint, sqlc.narg(tags)::text[], sqlc.narg(note)::text, sqlc.narg(sealed)::bytea)
ON CONFLICT (user_id, sha256) DO UPDATE
SET version = EXCLUDED.version, size = EXCLUDED.size, changed_at = now(),
    crypt_version = EXCLUDED.crypt_version, crypt_key_id = EXCLUDED.crypt_key_id,
    tags = EXCLUDED.tags, note = EXCLUDED.note, sealed = EXCLUDED.sealed,
    note_version = CASE WHEN @note_changed::boolean THEN EXCLUDED.note_version ELSE a.note_version END
RETURNING version, note_version, changed_at;

-- name: DeleteAnnotation :exec
DELETE FROM message_annotations WHERE user_id = @user_id AND sha256 = @sha256;

-- name: AnnotationVersions :many
-- The versions alone, for the offline feed (offlineAnnotations).
SELECT a.sha256::text AS sha256, a.version FROM message_annotations a
WHERE a.user_id = @user_id AND a.sha256 = ANY (@hashes::bpchar[]);

-- name: AnnotationUsers :many
-- The users with entries.
SELECT u.id FROM users u
WHERE EXISTS (SELECT 1 FROM message_annotations a WHERE a.user_id = u.id)
ORDER BY u.id;

-- name: SweepAnnotations :execrows
-- Deletes the entries that still have one of the versions, which are random
-- and so name one entry each: one changed since it was read stays. Locked
-- in the order of the hash, as a change locks them.
WITH gone AS (
    SELECT a.sha256 FROM message_annotations a
    WHERE a.user_id = @user_id AND a.sha256 = ANY (@hashes::bpchar[]) AND a.version = ANY (@versions::uuid[])
    ORDER BY a.sha256
    FOR UPDATE)
DELETE FROM message_annotations d USING gone WHERE d.user_id = @user_id AND d.sha256 = gone.sha256;

-- name: TryLockAnnotationTable :exec
-- The first statement of a change: refused at once (55P03) while a content
-- key is created or retired, or waits to be.
LOCK TABLE message_annotations IN ROW EXCLUSIVE MODE NOWAIT;

-- name: LockAnnotationTable :exec
-- The same lock, waited for: the first statement of the sweep and of the
-- removal of a user, before any user's row.
LOCK TABLE message_annotations IN ROW EXCLUSIVE MODE;

-- name: LockAnnotationForms :exec
-- Keeps every writer out while a content key is created or retired and the
-- entries change their form with it; readers go on. After the lock of
-- content_keys, before any account, group or user.
LOCK TABLE message_annotations IN SHARE ROW EXCLUSIVE MODE;

-- name: AnnotationsAfter :many
-- The next entries of all users, for a change of form and for verify.
SELECT a.user_id, a.sha256::text AS sha256, a.version, a.note_version, a.changed_at, a.crypt_version, a.crypt_key_id, a.tags, a.note, a.sealed FROM message_annotations a
WHERE (a.user_id, a.sha256) > (@after_user::bigint, @after_sha::bpchar)
ORDER BY a.user_id, a.sha256
LIMIT @row_limit;

-- name: SealAnnotations :execrows
-- A change of form alone: the version stays, so the change log gets nothing.
UPDATE message_annotations a
SET crypt_version = 1, crypt_key_id = @key_id::smallint, sealed = n.sealed, tags = NULL, note = NULL
FROM (SELECT unnest(@users::bigint[]) AS user_id, unnest(@hashes::bpchar[]) AS sha256, unnest(@sealed::bytea[]) AS sealed) n
WHERE a.user_id = n.user_id AND a.sha256 = n.sha256;

-- name: OpenAnnotations :execrows
-- The way back. Each element of tags is a JSON array, as PostgreSQL has no
-- arrays of arrays of different lengths; an empty note is none.
UPDATE message_annotations a
SET crypt_version = 0, crypt_key_id = NULL, sealed = NULL, note = NULLIF(n.note, ''),
    tags = ARRAY(SELECT t.tag FROM jsonb_array_elements_text(n.tags::jsonb) WITH ORDINALITY AS t (tag, i) ORDER BY t.i)
FROM (SELECT unnest(@users::bigint[]) AS user_id, unnest(@hashes::bpchar[]) AS sha256, unnest(@tags::text[]) AS tags, unnest(@notes::text[]) AS note) n
WHERE a.user_id = n.user_id AND a.sha256 = n.sha256;

-- name: AnnotationKeyInUse :one
-- Whether an entry names the content key (with ContentKeyInUse). It reads
-- the table once; it is asked only while an old key is live.
SELECT EXISTS (SELECT 1 FROM message_annotations WHERE crypt_version > 0 AND crypt_key_id = @key_id::smallint)::boolean;
