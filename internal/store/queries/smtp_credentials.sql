-- SMTP credentials of smtp accounts (#395): login secrets (kind 'login')
-- and journal addresses (kind 'journal', pklnx/archivum#21). Whether a
-- credential has expired is decided in Go with the caller's clock, so the
-- queries take @now where they need the time.
--
-- The lists leave out credentials that ended (revoked or expired) more
-- than 30 days before @now. Login secrets are deleted then; journal
-- addresses are kept until their account is purged, so that an import can
-- tell the account's old journal reports from others.

-- name: ListSMTPCredentials :many
SELECT id, account_id, kind, hint, created_at, expires_at, last_used_at, revoked_at
FROM smtp_credentials
WHERE account_id = @account_id
  AND (revoked_at IS NULL OR revoked_at >= sqlc.arg(now)::timestamptz - interval '30 days')
  AND (expires_at IS NULL OR expires_at >= sqlc.arg(now)::timestamptz - interval '30 days')
ORDER BY created_at DESC, id DESC;

-- name: ListAllSMTPCredentials :many
-- Every smtp account's credentials for admins, also of removed accounts.
SELECT c.id, c.account_id, c.kind, c.hint, c.created_at, c.expires_at, c.last_used_at, c.revoked_at,
       a.name AS account_name, a.removed_at AS account_removed_at, u.name AS owner_name
FROM smtp_credentials c
JOIN accounts a ON a.id = c.account_id
LEFT JOIN users u ON u.id = a.owner_id
WHERE (c.revoked_at IS NULL OR c.revoked_at >= sqlc.arg(now)::timestamptz - interval '30 days')
  AND (c.expires_at IS NULL OR c.expires_at >= sqlc.arg(now)::timestamptz - interval '30 days')
ORDER BY a.name, a.id, c.created_at DESC, c.id DESC;

-- name: LockUnrevokedSMTPCredentials :many
-- The account's row is locked by the caller. Only credentials of one kind:
-- a new login secret never supersedes a journal address, and the reverse.
SELECT id, created_at, expires_at FROM smtp_credentials
WHERE account_id = @account_id AND kind = @kind AND revoked_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: SupersedeSMTPCredential :exec
UPDATE smtp_credentials SET expires_at = sqlc.arg(expires_at)::timestamptz WHERE id = @id;

-- name: RevokeSupersededSMTPCredential :exec
UPDATE smtp_credentials SET revoked_at = sqlc.arg(now)::timestamptz, revoked_by = sqlc.narg(revoked_by) WHERE id = @id;

-- name: InsertSMTPCredential :one
INSERT INTO smtp_credentials (account_id, kind, secret_hash, hint, created_at, created_by)
VALUES (@account_id, @kind, @secret_hash, @hint, @now, sqlc.narg(created_by))
RETURNING id, created_at;

-- name: RevokeSMTPCredential :one
-- account is NULL for an admin, who may revoke any secret.
UPDATE smtp_credentials c SET revoked_at = sqlc.arg(now)::timestamptz, revoked_by = sqlc.narg(revoked_by)
FROM accounts a
WHERE c.id = @id AND c.revoked_at IS NULL AND a.id = c.account_id
  AND (sqlc.narg(account)::bigint IS NULL OR c.account_id = sqlc.narg(account))
RETURNING c.id, c.account_id, c.kind, c.hint, a.name AS account_name;

-- name: GetSMTPCredentialLogin :one
-- The login secret with its account's kind and state, whatever its own
-- state: the caller tells why a login is refused. A journal address never
-- logs in.
SELECT c.id, c.account_id, c.expires_at, c.revoked_at, c.last_used_at,
       a.kind, a.removed_at
FROM smtp_credentials c JOIN accounts a ON a.id = c.account_id
WHERE c.secret_hash = $1 AND c.kind = 'login';

-- name: GetSMTPCredentialState :one
-- A login secret by ID, for a session that logged in with it.
SELECT c.id, c.account_id, c.expires_at, c.revoked_at, c.last_used_at,
       a.kind, a.removed_at
FROM smtp_credentials c JOIN accounts a ON a.id = c.account_id
WHERE c.id = $1 AND c.kind = 'login';

-- name: GetSMTPJournalAddress :one
-- The journal address with its account's kind, state and the owner's
-- customer group (NULL without an owner), whatever its own state: the
-- caller tells why it is refused. A login secret is never a journal
-- address.
SELECT c.id, c.account_id, c.hint, c.expires_at, c.revoked_at, c.last_used_at,
       a.kind, a.enabled, a.removed_at, o.group_id
FROM smtp_credentials c JOIN accounts a ON a.id = c.account_id
LEFT JOIN users o ON o.id = a.owner_id
WHERE c.secret_hash = $1 AND c.kind = 'journal';

-- name: TouchSMTPCredential :exec
UPDATE smtp_credentials SET last_used_at = sqlc.arg(now)::timestamptz
WHERE id = @id AND (last_used_at IS NULL OR last_used_at < sqlc.arg(now)::timestamptz - interval '1 minute');

-- name: CountUsableSMTPCredentialsByOwner :many
-- Usable login secrets and journal addresses of the user's smtp accounts
-- that are not removed, by account.
SELECT a.id AS account_id, a.name AS account_name,
       count(*) FILTER (WHERE c.kind = 'login') AS logins,
       count(*) FILTER (WHERE c.kind = 'journal') AS journal
FROM smtp_credentials c JOIN accounts a ON a.id = c.account_id
WHERE a.owner_id = sqlc.arg(owner)::bigint AND a.removed_at IS NULL AND a.kind = 'smtp'
  AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at > sqlc.arg(now)::timestamptz)
GROUP BY a.id, a.name
ORDER BY a.name, a.id;

-- name: CountUsableSMTPCredentials :one
SELECT count(*) FILTER (WHERE kind = 'login') AS logins,
       count(*) FILTER (WHERE kind = 'journal') AS journal
FROM smtp_credentials
WHERE account_id = @account_id AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz);

-- name: DeleteOldSMTPCredentials :execrows
-- Revoked and expired login secrets stay listed for 30 days, then go.
-- Journal addresses stay until their account is purged (ON DELETE
-- CASCADE): they are never usable again, and the lists leave them out.
DELETE FROM smtp_credentials
WHERE kind = 'login'
  AND (revoked_at < sqlc.arg(now)::timestamptz - interval '30 days'
       OR expires_at < sqlc.arg(now)::timestamptz - interval '30 days');

-- name: ClearSMTPCredentialUser :exec
-- Clears the rows that name the user twice, before the user is deleted
-- (store.DeleteUser). Those that name them once are left to the foreign key.
UPDATE smtp_credentials SET created_by = NULL, revoked_by = NULL
WHERE created_by = @user_id::bigint AND revoked_by = @user_id::bigint;
