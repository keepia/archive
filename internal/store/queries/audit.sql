-- name: InsertAuditEntry :exec
-- at comes from the database clock (the column default). The group (#470)
-- is group_id if given, else that of group_user_id or of the owner of
-- group_account_id, as the change's transaction sees them; insertAudit
-- picks which by the entry's class. Neither found: NULL. Entries without a
-- device leave out device_id and device_name (00056), so that the CLI can
-- still record a backup while that migration is pending.
INSERT INTO audit_log (actor, user_id, user_name, api_key_id, api_key_name, action,
                       target_type, target_id, target_name, client_ip, user_agent_id, details, group_id)
VALUES (@actor, sqlc.narg(user_id), sqlc.narg(user_name), sqlc.narg(api_key_id), sqlc.narg(api_key_name), @action,
        sqlc.narg(target_type), sqlc.narg(target_id), sqlc.narg(target_name), sqlc.narg(client_ip), sqlc.narg(user_agent_id), @details,
        coalesce(sqlc.narg(group_id)::bigint,
                 (SELECT gu.group_id FROM users gu WHERE gu.id = sqlc.narg(group_user_id)::bigint),
                 (SELECT go.group_id FROM accounts ga JOIN users go ON go.id = ga.owner_id
                  WHERE ga.id = sqlc.narg(group_account_id)::bigint)));

-- name: InsertDeviceAuditEntry :exec
-- InsertAuditEntry for an entry of a device (#184).
INSERT INTO audit_log (actor, user_id, user_name, api_key_id, api_key_name, device_id, device_name, action,
                       target_type, target_id, target_name, client_ip, user_agent_id, details, group_id)
VALUES (@actor, sqlc.narg(user_id), sqlc.narg(user_name), sqlc.narg(api_key_id), sqlc.narg(api_key_name),
        @device_id, @device_name, @action,
        sqlc.narg(target_type), sqlc.narg(target_id), sqlc.narg(target_name), sqlc.narg(client_ip), sqlc.narg(user_agent_id), @details,
        coalesce(sqlc.narg(group_id)::bigint,
                 (SELECT gu.group_id FROM users gu WHERE gu.id = sqlc.narg(group_user_id)::bigint),
                 (SELECT go.group_id FROM accounts ga JOIN users go ON go.id = ga.owner_id
                  WHERE ga.id = sqlc.narg(group_account_id)::bigint)));

-- name: AuditGroupKnown :one
-- Whether a group id can be filtered by (#470): a current group, or one
-- since removed whose id entries still carry (audit_log_group_idx).
SELECT EXISTS (SELECT 1 FROM customer_groups WHERE id = @group_id::bigint)
    OR EXISTS (SELECT 1 FROM audit_log WHERE group_id = @group_id::bigint);

-- name: AuditUserAgentID :one
-- The id of a user agent, inserted if new. ON CONFLICT DO UPDATE would be
-- refused by the append-only trigger. Under READ COMMITTED a concurrent
-- insert of the same new string leaves both branches empty for the loser:
-- no row means run it once more.
WITH ins AS (
    INSERT INTO audit_user_agents (user_agent) VALUES (@user_agent)
    ON CONFLICT (user_agent) DO NOTHING
    RETURNING id)
SELECT id FROM ins
UNION ALL
SELECT id FROM audit_user_agents WHERE user_agent = @user_agent
LIMIT 1;

-- name: EnsureAuditPartitions :one
-- Creates the partitions of this month and months_ahead months; returns how
-- many it created.
SELECT audit_log_ensure_partitions(@months_ahead::integer)::integer;

-- name: ExportAuditEntries :many
-- One batch of the entries in [since, until) after (after_at, after_id), oldest
-- first, optionally of one user, and of one customer group or of none
-- (no_group: entries from before 1.4.0 and instance-level ones, #470).
SELECT l.id, l.at, l.actor, l.user_id, l.user_name, l.api_key_id, l.api_key_name, l.device_name, l.action,
       l.target_type, l.target_id, l.target_name, l.client_ip, ua.user_agent, l.details, l.group_id
FROM audit_log l
LEFT JOIN audit_user_agents ua ON ua.id = l.user_agent_id
WHERE l.at >= @since AND l.at < @until
  AND (sqlc.narg(user_id)::bigint IS NULL OR l.user_id = sqlc.narg(user_id))
  AND (sqlc.narg(group_id)::bigint IS NULL OR l.group_id = sqlc.narg(group_id))
  AND (NOT @no_group::boolean OR l.group_id IS NULL)
  AND l.action LIKE ANY (@patterns::text[])
  AND (l.at, l.id) > (@after_at::timestamptz, @after_id::bigint)
ORDER BY l.at, l.id
LIMIT @lim;

-- name: ListAuditEntries :many
-- A page of every user's entries in [since, until), newest first, for
-- admins; optionally narrowed to the entries whose user is one of user_ids
-- or whose actor is one of actors (a union; both empty means all). coalesce
-- because pgx sends a nil slice as NULL. no_group keeps only the entries
-- without a customer group (#470: from before 1.4.0, or instance-level),
-- still read through the pkey; one group: ListAuditEntriesForGroup.
-- subject is the message's subject only if the viewer has a location of it.
SELECT l.id, l.at, l.actor, l.user_id, l.user_name, l.api_key_name, l.device_name, l.action,
       l.target_type, l.target_id, l.target_name, l.client_ip, ua.user_agent, l.details,
       s.subject, l.group_id,
       -- The subject of a sealed row (#22) is in sealed_meta, opened in Go;
       -- 0 and '' without a row.
       coalesce(s.sha256::text, '')::text AS subject_sha256, coalesce(s.store_id, 0)::bigint AS subject_store,
       coalesce(s.crypt_version, 0)::smallint AS subject_crypt_version, s.sealed_meta AS subject_sealed
FROM audit_log l
LEFT JOIN audit_user_agents ua ON ua.id = l.user_agent_id
LEFT JOIN LATERAL (
    SELECT m.subject, m.sha256, m.store_id, m.crypt_version, m.sealed_meta FROM messages m
    WHERE l.target_type = 'message' AND m.sha256 = l.target_id::bpchar
      AND EXISTS (SELECT 1 FROM message_locations ml
                  JOIN folders f ON f.id = ml.folder_id
                  JOIN accounts a ON a.id = f.account_id
                  WHERE ml.message_sha256 = m.sha256 AND ml.store_id = m.store_id AND a.owner_id = @viewer::bigint)
    ORDER BY m.store_id LIMIT 1
) s ON true
WHERE l.at >= @since AND l.at < @until
  AND ((coalesce(cardinality(@user_ids::bigint[]), 0) = 0 AND coalesce(cardinality(@actors::text[]), 0) = 0)
       OR l.user_id = ANY (@user_ids::bigint[]) OR l.actor = ANY (@actors::text[]))
  AND (NOT @no_group::boolean OR l.group_id IS NULL)
  AND l.action LIKE ANY (@patterns::text[])
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL OR (l.at, l.id) < (sqlc.narg(cursor_at), @cursor_id::bigint))
ORDER BY l.at DESC, l.id DESC
LIMIT @lim;

-- name: ListAuditEntriesForUser :many
-- A page of one user's own entries, newest first. A separate query rather
-- than "user_id IS NULL OR", so that a cached generic plan still uses
-- audit_log_user_idx. group_id only keeps the row type of
-- ListAuditEntries: a non-admin's page never shows a group.
SELECT l.id, l.at, l.actor, l.user_id, l.user_name, l.api_key_name, l.device_name, l.action,
       l.target_type, l.target_id, l.target_name, l.client_ip, ua.user_agent, l.details,
       s.subject, l.group_id,
       -- The subject of a sealed row (#22) is in sealed_meta, opened in Go;
       -- 0 and '' without a row.
       coalesce(s.sha256::text, '')::text AS subject_sha256, coalesce(s.store_id, 0)::bigint AS subject_store,
       coalesce(s.crypt_version, 0)::smallint AS subject_crypt_version, s.sealed_meta AS subject_sealed
FROM audit_log l
LEFT JOIN audit_user_agents ua ON ua.id = l.user_agent_id
LEFT JOIN LATERAL (
    SELECT m.subject, m.sha256, m.store_id, m.crypt_version, m.sealed_meta FROM messages m
    WHERE l.target_type = 'message' AND m.sha256 = l.target_id::bpchar
      AND EXISTS (SELECT 1 FROM message_locations ml
                  JOIN folders f ON f.id = ml.folder_id
                  JOIN accounts a ON a.id = f.account_id
                  WHERE ml.message_sha256 = m.sha256 AND ml.store_id = m.store_id AND a.owner_id = @user_id::bigint)
    ORDER BY m.store_id LIMIT 1
) s ON true
WHERE l.user_id = @user_id::bigint
  AND l.at >= @since AND l.at < @until
  AND l.action LIKE ANY (@patterns::text[])
  AND (sqlc.narg(grant_id)::bigint IS NULL OR l.details -> 'auditor_grant' = to_jsonb(sqlc.narg(grant_id)::bigint))
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL OR (l.at, l.id) < (sqlc.narg(cursor_at), @cursor_id::bigint))
ORDER BY l.at DESC, l.id DESC
LIMIT @lim;

-- name: ListAuditEntriesForGroup :many
-- A page of one customer group's entries in [since, until), newest first,
-- for admins (#470), narrowed like ListAuditEntries by user_ids and actors
-- (a union, intersected with the group). A separate query, so that a cached
-- generic plan still reads the partial index audit_log_group_idx
-- (group_id, at, id) backward; group_id = implies its predicate.
SELECT l.id, l.at, l.actor, l.user_id, l.user_name, l.api_key_name, l.device_name, l.action,
       l.target_type, l.target_id, l.target_name, l.client_ip, ua.user_agent, l.details,
       s.subject, l.group_id,
       -- The subject of a sealed row (#22) is in sealed_meta, opened in Go;
       -- 0 and '' without a row.
       coalesce(s.sha256::text, '')::text AS subject_sha256, coalesce(s.store_id, 0)::bigint AS subject_store,
       coalesce(s.crypt_version, 0)::smallint AS subject_crypt_version, s.sealed_meta AS subject_sealed
FROM audit_log l
LEFT JOIN audit_user_agents ua ON ua.id = l.user_agent_id
LEFT JOIN LATERAL (
    SELECT m.subject, m.sha256, m.store_id, m.crypt_version, m.sealed_meta FROM messages m
    WHERE l.target_type = 'message' AND m.sha256 = l.target_id::bpchar
      AND EXISTS (SELECT 1 FROM message_locations ml
                  JOIN folders f ON f.id = ml.folder_id
                  JOIN accounts a ON a.id = f.account_id
                  WHERE ml.message_sha256 = m.sha256 AND ml.store_id = m.store_id AND a.owner_id = @viewer::bigint)
    ORDER BY m.store_id LIMIT 1
) s ON true
WHERE l.group_id = @group_id::bigint
  AND l.at >= @since AND l.at < @until
  AND ((coalesce(cardinality(@user_ids::bigint[]), 0) = 0 AND coalesce(cardinality(@actors::text[]), 0) = 0)
       OR l.user_id = ANY (@user_ids::bigint[]) OR l.actor = ANY (@actors::text[]))
  AND l.action LIKE ANY (@patterns::text[])
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL OR (l.at, l.id) < (sqlc.narg(cursor_at), @cursor_id::bigint))
ORDER BY l.at DESC, l.id DESC
LIMIT @lim;

-- name: ListAuditEntriesForGrant :many
-- A page of one auditor grant's entries in [since, until), newest first,
-- for admins (#393): every entry of a grant carries its owner in
-- via_owners, so the partial GIN index audit_log_via_owners_idx finds
-- them; auditor_grant then keeps the grant's. Narrowed like
-- ListAuditEntries by user_ids and actors, and by one group or none.
SELECT l.id, l.at, l.actor, l.user_id, l.user_name, l.api_key_name, l.device_name, l.action,
       l.target_type, l.target_id, l.target_name, l.client_ip, ua.user_agent, l.details,
       s.subject, l.group_id,
       -- The subject of a sealed row (#22) is in sealed_meta, opened in Go;
       -- 0 and '' without a row.
       coalesce(s.sha256::text, '')::text AS subject_sha256, coalesce(s.store_id, 0)::bigint AS subject_store,
       coalesce(s.crypt_version, 0)::smallint AS subject_crypt_version, s.sealed_meta AS subject_sealed
FROM audit_log l
LEFT JOIN audit_user_agents ua ON ua.id = l.user_agent_id
LEFT JOIN LATERAL (
    SELECT m.subject, m.sha256, m.store_id, m.crypt_version, m.sealed_meta FROM messages m
    WHERE l.target_type = 'message' AND m.sha256 = l.target_id::bpchar
      AND EXISTS (SELECT 1 FROM message_locations ml
                  JOIN folders f ON f.id = ml.folder_id
                  JOIN accounts a ON a.id = f.account_id
                  WHERE ml.message_sha256 = m.sha256 AND ml.store_id = m.store_id AND a.owner_id = @viewer::bigint)
    ORDER BY m.store_id LIMIT 1
) s ON true
WHERE l.details ? 'via_owners'
  AND l.details -> 'via_owners' @> to_jsonb(@owner_id::bigint)
  AND l.details -> 'auditor_grant' = to_jsonb(@grant_id::bigint)
  AND l.at >= @since AND l.at < @until
  AND ((coalesce(cardinality(@user_ids::bigint[]), 0) = 0 AND coalesce(cardinality(@actors::text[]), 0) = 0)
       OR l.user_id = ANY (@user_ids::bigint[]) OR l.actor = ANY (@actors::text[]))
  AND (sqlc.narg(group_id)::bigint IS NULL OR l.group_id = sqlc.narg(group_id))
  AND (NOT @no_group::boolean OR l.group_id IS NULL)
  AND l.action LIKE ANY (@patterns::text[])
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL OR (l.at, l.id) < (sqlc.narg(cursor_at), @cursor_id::bigint))
ORDER BY l.at DESC, l.id DESC
LIMIT @lim;

-- name: ListSharedReadsForOwner :many
-- A page of other users' reads of the owner's shared accounts in [since,
-- until), newest first (#389): the entries whose via_owners holds the
-- owner. details ? 'via_owners' repeats the partial index's predicate:
-- without it the planner walks every partition through the pkey. No client
-- address, user agent, API key name or device name: the owner sees time,
-- user, action and message only. by_auditor (#393): the entry's user is an auditor, or,
-- once that user was removed, the entry names a grant and is none of the
-- grant changes, which only owners, admins and the command line write (a
-- member's entries never name a grant; entries without a user are the
-- command line's). Such entries, and every auditor.* entry, get
-- auditorView instead of shareView. A user's role never changes. grant_id
-- keeps only the entries of one grant.
SELECT l.id, l.at, l.actor, l.user_id, l.user_name, l.action,
       l.target_type, l.target_id, l.target_name, l.details,
       (l.user_id IS NOT NULL
        AND coalesce((SELECT u.is_auditor FROM users u WHERE u.id = l.user_id),
                     l.details ? 'auditor_grant'
                     AND l.action NOT IN ('auditor.grant', 'auditor.extend', 'auditor.revoke', 'auditor.grant_change')))::boolean AS by_auditor
FROM audit_log l
WHERE l.details ? 'via_owners'
  AND l.details -> 'via_owners' @> to_jsonb(@owner_id::bigint)
  AND l.user_id IS DISTINCT FROM @owner_id::bigint
  AND l.at >= @since AND l.at < @until
  AND l.action LIKE ANY (@patterns::text[])
  AND (sqlc.narg(grant_id)::bigint IS NULL OR l.details -> 'auditor_grant' = to_jsonb(sqlc.narg(grant_id)::bigint))
  AND (sqlc.narg(cursor_at)::timestamptz IS NULL OR (l.at, l.id) < (sqlc.narg(cursor_at), @cursor_id::bigint))
ORDER BY l.at DESC, l.id DESC
LIMIT @lim;

-- name: AuditSubjects :many
-- The subjects of the given messages that have a location in one of the
-- accounts, in a folder and the period of the scope (#393): what the Log
-- page shows of a message the viewer may read.
SELECT DISTINCT ON (m.sha256) m.sha256::text AS sha256, m.subject,
       -- A sealed row (#22): its subject is in sealed_meta, opened in Go.
       m.store_id, m.crypt_version, m.sealed_meta
FROM messages m
WHERE m.sha256 = ANY (@shas::bpchar[])
  AND (sqlc.narg(scope_after)::timestamptz IS NULL OR m.sort_at >= sqlc.narg(scope_after)::timestamptz)
  AND (sqlc.narg(scope_before)::timestamptz IS NULL OR m.sort_at < sqlc.narg(scope_before)::timestamptz)
  AND EXISTS (SELECT 1 FROM message_locations ml
              JOIN folders f ON f.id = ml.folder_id
              WHERE ml.message_sha256 = m.sha256 AND ml.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
                AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(ml.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[])))
ORDER BY m.sha256, m.store_id;
