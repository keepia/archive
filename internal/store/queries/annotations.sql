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
SELECT a.sha256::text AS sha256, a.version, a.note_version, a.tags, a.note, a.changed_at FROM message_annotations a
WHERE a.user_id = @user_id AND a.sha256 = ANY (@hashes::bpchar[])
ORDER BY a.sha256;

-- name: LockAnnotations :many
-- AnnotationsOf for a change: locked in the order of the hash, as the
-- sweep locks them.
SELECT a.sha256::text AS sha256, a.version, a.note_version, a.tags, a.note, a.changed_at FROM message_annotations a
WHERE a.user_id = @user_id AND a.sha256 = ANY (@hashes::bpchar[])
ORDER BY a.sha256
FOR UPDATE;

-- name: TryAnnotationTurn :one
-- One change of a user's entries at a time, until the transaction ends.
SELECT pg_try_advisory_xact_lock(@class::int, @user_id::int)::boolean;

-- name: AnnotationTotals :one
SELECT count(*) AS messages, coalesce(sum(size), 0)::bigint AS bytes FROM message_annotations WHERE user_id = @user_id;

-- name: SaveAnnotation :one
-- note_changed: the note gets a new version; otherwise it keeps its own.
INSERT INTO message_annotations AS a (user_id, sha256, version, note_version, size, tags, note)
VALUES (@user_id, @sha256, gen_random_uuid(), CASE WHEN sqlc.narg(note)::text IS NOT NULL THEN gen_random_uuid() END,
        @size, @tags::text[], sqlc.narg(note)::text)
ON CONFLICT (user_id, sha256) DO UPDATE
SET version = EXCLUDED.version, size = EXCLUDED.size, tags = EXCLUDED.tags, note = EXCLUDED.note, changed_at = now(),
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
