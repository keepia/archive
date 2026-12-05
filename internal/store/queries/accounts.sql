-- name: CreateAccount :one
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, included_folders, excluded_folders, enabled, owner_id, kind,
                      sync_interval_seconds)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING id, created_at, version;

-- name: CreateOAuthAccount :one
-- An OAuth account (keepia/archive#3); its sealed token follows with
-- SetOAuthToken in the same transaction, once the ID is known.
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, included_folders, excluded_folders, enabled, owner_id, kind,
                      sync_interval_seconds, auth, oauth_provider, oauth_subject)
VALUES ($1, $2, $3, $4, $5, ''::bytea, $6, $7, $8, $9, 'imap', $10, 'oauth2', @oauth_provider, @oauth_subject)
RETURNING id, created_at, version;

-- name: SetOAuthToken :execrows
-- Only for a new OAuth account, inside the transaction that creates it.
UPDATE accounts SET oauth_token_enc = @token_enc WHERE id = @id AND auth = 'oauth2';

-- name: GetOAuthToken :one
-- The sealed refresh token of an OAuth account as stored now (NULL once
-- removed), read right before each refresh.
SELECT auth, oauth_provider, oauth_token_enc, oauth_refused_at, removed_at FROM accounts WHERE id = @id;

-- name: ReplaceOAuthToken :execrows
-- Compare-and-swap of a rotated refresh token: only if the stored token is
-- still the one that was refreshed. A refresh that worked also ends a
-- refusal. The account's logical state does not change, so the version
-- stays (an open edit gets no stale error).
UPDATE accounts SET oauth_token_enc = @new_enc, oauth_refused_at = NULL
WHERE id = @id AND auth = 'oauth2' AND removed_at IS NULL AND oauth_token_enc = @old_enc;

-- name: SetOAuthRefused :execrows
-- Flags the grant as refused, only if the stored token is still the one the
-- provider refused: a sync that started before a reconnect cannot flag the
-- new grant. The first refusal's time stays. No version change.
UPDATE accounts SET oauth_refused_at = coalesce(oauth_refused_at, now())
WHERE id = @id AND auth = 'oauth2' AND removed_at IS NULL AND oauth_token_enc = @token_enc;

-- name: ClearOAuthRefused :execrows
-- Ends a refusal after a successful refresh with the stored token. No
-- version change.
UPDATE accounts SET oauth_refused_at = NULL
WHERE id = @id AND oauth_refused_at IS NOT NULL AND oauth_token_enc = @token_enc;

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
-- Keeps the archived data; wipes the credentials: the password and an
-- OAuth account's refresh token.
UPDATE accounts
SET removed_at = now(), enabled = FALSE, password_enc = ''::bytea, oauth_token_enc = NULL, oauth_refused_at = NULL,
    version = version + 1, updated_at = now()
WHERE id = $1 AND removed_at IS NULL;

-- name: GetAccount :one
SELECT sqlc.embed(a), o.group_id FROM accounts a LEFT JOIN users o ON o.id = a.owner_id WHERE a.id = $1;

-- name: UserOwnsAccounts :one
SELECT EXISTS (SELECT 1 FROM accounts WHERE owner_id = $1);

-- name: AccountStoreID :one
-- The message store the account's saves write into (#35, part 2).
SELECT store_id FROM accounts WHERE id = @id;
