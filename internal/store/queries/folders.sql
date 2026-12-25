-- name: GetOrCreateFolder :one
INSERT INTO folders (account_id, name) VALUES ($1, $2)
ON CONFLICT (account_id, name) DO UPDATE SET name = EXCLUDED.name
RETURNING id, uidvalidity, last_uid, last_reconciled_at;

-- name: SetFolderDelimiters :execrows
-- Records the hierarchy delimiters from a LIST answer for the account's
-- folders that have a row, also those the sync skips; writes only changes.
UPDATE folders f SET delimiter = v.delimiter
-- Two unnests in the select list are zipped (same length, from Go).
FROM (SELECT unnest(@names::text[]) AS name, unnest(@delimiters::text[]) AS delimiter) v
WHERE f.account_id = @account_id AND f.name = v.name AND f.delimiter IS DISTINCT FROM v.delimiter;

-- name: ResetFolder :execrows
UPDATE folders SET uidvalidity = $2, last_uid = 0 WHERE id = $1;

-- name: AdvanceFolder :exec
UPDATE folders SET last_uid = GREATEST(last_uid, @last_uid::bigint), last_synced_at = now() WHERE id = @id;

-- name: CapFolderLastUID :execrows
-- Moves the folder's last UID back to at most @last_uid: a sync that
-- stopped before a message it cannot archive must fetch it again.
UPDATE folders SET last_uid = LEAST(last_uid, @last_uid::bigint) WHERE id = @id;

-- name: TouchFolder :execrows
UPDATE folders SET last_synced_at = now() WHERE id = $1;

-- name: LocationsInFolder :many
-- The hashes of a batch that have a location in the folder. The scan of
-- GroupHasLocations, over one folder: = ANY and not =, with which the
-- ORDER BY would no longer ask for the order by folder. Runs in
-- folderLookup.
SELECT DISTINCT l.message_sha256::text AS sha256
FROM (
    SELECT ml.message_sha256 FROM message_locations ml
    WHERE ml.folder_id = ANY (ARRAY(SELECT @folder_id::bigint))
      AND ml.message_sha256 = ANY (ARRAY(SELECT unnest(@shas::bpchar[])))
    ORDER BY ml.folder_id, ml.message_sha256
    OFFSET 0
) l;

-- name: SwitchFolderLookup :one
-- The plan settings of the lookups that folderLookup runs, until
-- RestoreFolderLookup or the end of the transaction, and the values before.
-- Without sorts and sequential scans only message_locations_folder_sha_idx
-- gives those lookups the order they ask for, and index scans are on also
-- where the server has them off. No JIT compilation, which the estimate for
-- many folders would start.
WITH old AS MATERIALIZED (
    SELECT current_setting('jit') AS jit, current_setting('enable_indexscan') AS indexscan,
           current_setting('enable_seqscan') AS seqscan, current_setting('enable_sort') AS sort,
           current_setting('enable_incremental_sort') AS incremental_sort
)
SELECT old.jit::text AS jit, old.indexscan::text AS indexscan, old.seqscan::text AS seqscan,
       old.sort::text AS sort, old.incremental_sort::text AS incremental_sort,
       set_config('jit', 'off', true), set_config('enable_indexscan', 'on', true),
       set_config('enable_seqscan', 'off', true), set_config('enable_sort', 'off', true),
       set_config('enable_incremental_sort', 'off', true)
FROM old;

-- name: RestoreFolderLookup :exec
-- Sets the values that SwitchFolderLookup returned, so that the rest of the
-- transaction is planned as before.
SELECT set_config('jit', @jit::text, true), set_config('enable_indexscan', @indexscan::text, true),
       set_config('enable_seqscan', @seqscan::text, true), set_config('enable_sort', @sort::text, true),
       set_config('enable_incremental_sort', @incremental_sort::text, true);
