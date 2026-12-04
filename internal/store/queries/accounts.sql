-- name: CreateAccount :one
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, included_folders, excluded_folders, enabled, owner_id, kind,
                      sync_interval_seconds)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING id, created_at, version;

-- name: UpdatePassword :execrows
-- Only for a new account, inside the transaction that creates it.
UPDATE accounts SET password_enc = $2 WHERE id = $1;

-- name: ReplacePassword :execrows
-- Compare-and-swap: only if the password is still the one that was read.
-- The logical state does not change, so the version stays.
UPDATE accounts SET password_enc = @new_enc WHERE id = @id AND password_enc = @old_enc;

-- name: LockAccount :one
-- The row stays locked until the transaction ends.
SELECT * FROM accounts WHERE id = $1 FOR UPDATE;

-- name: WriteAccount :exec
UPDATE accounts
SET name = @name, host = @host, port = @port, tls_mode = @tls_mode, username = @username,
    password_enc = @password_enc, included_folders = @included_folders,
    excluded_folders = @excluded_folders, enabled = @enabled,
    sync_interval_seconds = @sync_interval_seconds,
    version = version + 1, updated_at = now()
WHERE id = @id;

-- name: CountAccountLocations :one
SELECT count(*) FROM message_locations l
JOIN folders f ON f.id = l.folder_id
WHERE f.account_id = $1;

-- name: DeleteAccountFolders :exec
DELETE FROM folders WHERE account_id = $1;

-- name: DeleteAccount :execrows
DELETE FROM accounts WHERE id = $1;

-- name: ListAccountsByName :many
-- Accounts of all users with this name, for the CLI. Every account read
-- carries its owner's customer group (NULL without an owner), for the
-- storage gate (#397).
SELECT sqlc.embed(a), o.group_id FROM accounts a LEFT JOIN users o ON o.id = a.owner_id
WHERE a.name = $1 ORDER BY a.owner_id NULLS FIRST;

-- name: GetOwnedAccount :one
SELECT sqlc.embed(a), o.group_id FROM accounts a LEFT JOIN users o ON o.id = a.owner_id
WHERE a.owner_id = $1 AND a.name = $2;

-- name: ListOwnedAccounts :many
SELECT sqlc.embed(a), o.group_id FROM accounts a LEFT JOIN users o ON o.id = a.owner_id
WHERE a.owner_id = $1 ORDER BY a.name;

-- name: SetAccountOwner :execrows
UPDATE accounts SET owner_id = $2, version = version + 1, updated_at = now() WHERE id = $1;

-- name: LockUnownedAccounts :many
-- The accounts without an owner, which the first user adopts, locked in id
-- order: the adoption waits for saves in flight into them (their FOR KEY
-- SHARE, store.lockAccountGroup).
SELECT id FROM accounts WHERE owner_id IS NULL ORDER BY id FOR UPDATE;

-- name: AdoptUnownedAccounts :execrows
UPDATE accounts SET owner_id = $1, version = version + 1, updated_at = now() WHERE owner_id IS NULL;

-- name: CountOwnedAccounts :many
SELECT owner_id, count(*) AS accounts FROM accounts WHERE owner_id IS NOT NULL GROUP BY owner_id;

-- name: ListAccounts :many
SELECT sqlc.embed(a), o.group_id FROM accounts a LEFT JOIN users o ON o.id = a.owner_id ORDER BY a.name;

-- name: RemoveAccount :execrows
-- Keeps the archived data; wipes the credentials.
UPDATE accounts
SET removed_at = now(), enabled = FALSE, password_enc = ''::bytea, version = version + 1, updated_at = now()
WHERE id = $1 AND removed_at IS NULL;

-- name: GetAccount :one
SELECT sqlc.embed(a), o.group_id FROM accounts a LEFT JOIN users o ON o.id = a.owner_id WHERE a.id = $1;

-- name: UserOwnsAccounts :one
SELECT EXISTS (SELECT 1 FROM accounts WHERE owner_id = $1);

-- name: AccountStoreID :one
-- The message store the account's saves write into (#35, part 2).
SELECT store_id FROM accounts WHERE id = @id;
