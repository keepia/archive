-- Access by address (pklnx/archivum#128, part 2): the owner of an smtp
-- (journal) account lets users of their group read the journal mail of
-- given addresses within periods of whole days in UTC. Days go in and out
-- as text, YYYY-MM-DD: Go never converts a day.

-- name: ListUserAddressAccess :many
-- A reader's entries, for their scope: only on smtp accounts whose owner
-- is in the reader's group (a stray row grants nothing, as for shares),
-- with the days turned into the instants the predicate compares:
-- [valid_from 00:00 UTC, valid_until + 1 day 00:00 UTC); an open end is
-- 9999-12-31 00:00 UTC (a Go array holds no NULL), and valid_until is ''
-- for it. sealed: the
-- account's envelopes may be sealed, so its keys need tags.
SELECT x.id, x.account_id, x.address,
       (x.valid_from::timestamp AT TIME ZONE 'UTC')::timestamptz AS from_at,
       coalesce((x.valid_until + 1)::timestamp AT TIME ZONE 'UTC', '9999-12-31T00:00:00Z'::timestamptz)::timestamptz AS until_at,
       to_char(x.valid_from, 'YYYY-MM-DD')::text AS valid_from,
       coalesce(to_char(x.valid_until, 'YYYY-MM-DD'), '')::text AS valid_until,
       (a.content_encryption <> 'off')::boolean AS sealed,
       EXISTS (SELECT 1 FROM address_access y
               JOIN users yr ON yr.id = y.user_id
               WHERE y.account_id = x.account_id AND y.address = x.address AND y.user_id <> x.user_id
                 AND yr.group_id = o.group_id
                 AND y.valid_from <= coalesce(x.valid_until, 'infinity'::date)
                 AND x.valid_from <= coalesce(y.valid_until, 'infinity'::date))::boolean AS shared
FROM address_access x
JOIN accounts a ON a.id = x.account_id
JOIN users o ON o.id = a.owner_id
WHERE x.user_id = sqlc.arg(user_id)::bigint
  AND a.kind = 'smtp'
  AND a.owner_id <> sqlc.arg(user_id)::bigint
  AND o.group_id = (SELECT v.group_id FROM users v WHERE v.id = sqlc.arg(user_id)::bigint)
ORDER BY x.account_id, x.address, x.valid_from, x.id;

-- name: ListAccountAddressAccess :many
-- The entries of one account, for its owner and the command line: only
-- readers in the owner's group, so a stray row never shows the owner a
-- name of another group. shared: another reader holds the address in an
-- overlapping period.
SELECT x.id, x.account_id, x.user_id, r.name AS user_name, x.address,
       to_char(x.valid_from, 'YYYY-MM-DD')::text AS valid_from,
       coalesce(to_char(x.valid_until, 'YYYY-MM-DD'), '')::text AS valid_until,
       x.source, x.created_at,
       EXISTS (SELECT 1 FROM address_access y
               JOIN users yr ON yr.id = y.user_id
               WHERE y.account_id = x.account_id AND y.address = x.address AND y.user_id <> x.user_id
                 AND yr.group_id = o.group_id
                 AND y.valid_from <= coalesce(x.valid_until, 'infinity'::date)
                 AND x.valid_from <= coalesce(y.valid_until, 'infinity'::date))::boolean AS shared
FROM address_access x
JOIN users r ON r.id = x.user_id
JOIN accounts a ON a.id = x.account_id
JOIN users o ON o.id = a.owner_id
WHERE x.account_id = ANY (@account_ids::bigint[]) AND r.group_id = o.group_id
ORDER BY x.account_id, x.address, x.valid_from, r.name, x.id;

-- name: ListReaderAddressAccess :many
-- The entries a user holds as reader, with the account as owner/name: for
-- an admin's view of the user. Only accounts whose owner is in the user's
-- group, as ListUserAddressAccess.
SELECT x.id, x.account_id, a.name AS account, o.name AS owner, x.address,
       to_char(x.valid_from, 'YYYY-MM-DD')::text AS valid_from,
       coalesce(to_char(x.valid_until, 'YYYY-MM-DD'), '')::text AS valid_until,
       x.source, x.created_at
FROM address_access x
JOIN accounts a ON a.id = x.account_id
JOIN users o ON o.id = a.owner_id
JOIN users r ON r.id = x.user_id
WHERE x.user_id = sqlc.arg(user_id)::bigint AND o.group_id = r.group_id
ORDER BY o.name, a.name, x.address, x.valid_from, x.id;

-- name: GetAddressAccess :one
-- One entry with its account's owner and the reader, locked: a change or
-- removal locks the account first (LockAccount), then the entry.
SELECT x.id, x.account_id, x.user_id, r.name AS user_name, x.address,
       to_char(x.valid_from, 'YYYY-MM-DD')::text AS valid_from,
       coalesce(to_char(x.valid_until, 'YYYY-MM-DD'), '')::text AS valid_until,
       x.source
FROM address_access x
JOIN users r ON r.id = x.user_id
WHERE x.id = @id
FOR UPDATE OF x;

-- name: ReadAddressAccess :one
-- One entry with its reader, unlocked: to name it, not to change it.
SELECT x.id, x.account_id, x.user_id, r.name AS user_name, x.address,
       to_char(x.valid_from, 'YYYY-MM-DD')::text AS valid_from,
       coalesce(to_char(x.valid_until, 'YYYY-MM-DD'), '')::text AS valid_until,
       x.source
FROM address_access x
JOIN users r ON r.id = x.user_id
WHERE x.id = @id;

-- name: AddressAccessAccount :one
-- The account of an entry, read without locks: the change locks the
-- account and then the entry, and checks the account again.
SELECT account_id FROM address_access WHERE id = @id;

-- name: InsertAddressAccess :one
INSERT INTO address_access (account_id, user_id, address, valid_from, valid_until, created_by)
VALUES (@account_id, @user_id, @address, to_date(@valid_from::text, 'YYYY-MM-DD'), to_date(sqlc.narg(valid_until)::text, 'YYYY-MM-DD'), sqlc.narg(created_by))
RETURNING id;

-- name: UpdateAddressAccessPeriod :execrows
UPDATE address_access
SET valid_from = to_date(@valid_from::text, 'YYYY-MM-DD'), valid_until = to_date(sqlc.narg(valid_until)::text, 'YYYY-MM-DD'), changed_at = now()
WHERE id = @id;

-- name: DeleteAddressAccess :execrows
DELETE FROM address_access WHERE id = @id;

-- name: AddressAccessOverlap :one
-- Whether the reader holds the address on the account in a period that
-- overlaps [valid_from, valid_until] (NULL: open), other than entry
-- except_id.
SELECT EXISTS (
    SELECT 1 FROM address_access
    WHERE account_id = @account_id AND user_id = @user_id AND address = @address AND id <> @except_id::bigint
      AND valid_from <= coalesce(to_date(sqlc.narg(valid_until)::text, 'YYYY-MM-DD'), 'infinity'::date)
      AND to_date(@valid_from::text, 'YYYY-MM-DD') <= coalesce(valid_until, 'infinity'::date))::boolean;

-- name: CountAddressAccess :one
-- The entries of an account, and of one reader on it.
SELECT count(*)::bigint AS account_entries,
       count(*) FILTER (WHERE user_id = sqlc.arg(user_id)::bigint)::bigint AS user_entries
FROM address_access WHERE account_id = @account_id;

-- name: AddressIsReceiving :one
-- Whether the journal copies are delivered to this address: an address of
-- any smtp account.
SELECT EXISTS (SELECT 1 FROM smtp_addresses WHERE address = @address)::boolean;

-- name: CountUserAddressAccess :one
-- The entries a user holds as reader (what removing the user deletes).
SELECT count(*)::bigint FROM address_access WHERE user_id = @user_id;

-- name: AddressAccessEnded :one
-- The entries the group-change triggers of 00059 ended in this
-- transaction, as JSON; '' if none.
SELECT coalesce(current_setting('archivum.address_access_ended', true), '')::text;

-- name: AddressMatches :many
-- Access by address: up to row_limit hashes the scope's address entries
-- open, found through envelopes_addr_keys_idx and checked by the address
-- arm of the location predicate. SearchMessages and the thread queries
-- narrow a scope of only address accounts to them (address_narrow); with
-- more, they walk as for every other scope.
SELECT DISTINCT l.message_sha256::text AS sha256
FROM envelopes e
JOIN message_locations l ON l.id = e.location_id
JOIN folders f ON f.id = l.folder_id
WHERE e.addr_keys && @all_keys::text[]
  AND f.account_id = ANY (@scope_address_accounts::bigint[])
  AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[],
                            @scope_address_keys::text[], @scope_address_from::timestamptz[],
                            @scope_address_until::timestamptz[])
LIMIT @row_limit;

-- name: AddressFolderCounts :many
-- The number of distinct messages per folder that the scope's address
-- entries open, through envelopes_addr_keys_idx: its cost grows with the
-- reader's messages, not with the journal. Only the journal folder.
SELECT f.account_id, f.name AS folder, count(DISTINCT l.message_sha256)::bigint AS messages
FROM envelopes e
JOIN message_locations l ON l.id = e.location_id
JOIN folders f ON f.id = l.folder_id
WHERE e.addr_keys && @all_keys::text[]
  AND f.name = @folder::text
  AND f.account_id = ANY (@scope_address_accounts::bigint[])
  AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[],
                            @scope_address_keys::text[], @scope_address_from::timestamptz[],
                            @scope_address_until::timestamptz[])
GROUP BY f.account_id, f.name;
