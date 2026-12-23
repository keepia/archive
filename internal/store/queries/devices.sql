-- Device sign-in for native clients (pklnx/archivum#184). Every path that
-- changes a user's devices or sign-ins takes the user row first (lockUser),
-- then authorization or device rows; a refresh locks only its device row.
-- A change by another user also locks the actor's row FOR KEY SHARE, in
-- the users lock order (store.lockOwnerAndActor), before any device row.
-- The lifetimes (access token 15 minutes, refresh token 60 days, code 60
-- seconds) are the constants of devices.go.

-- name: SessionOfUserExists :one
-- The confirming session still exists and authenticate would still accept
-- it (expiry and idle cutoff, as GetSession).
SELECT EXISTS (
    SELECT 1 FROM sessions
    WHERE id = @id AND user_id = @user_id AND expires_at > now() AND last_seen_at > @idle_cutoff
);

-- name: CountActiveDevices :one
SELECT count(*) FROM devices
WHERE user_id = $1 AND revoked_at IS NULL AND refresh_expires_at > now();

-- name: CountOpenDeviceAuthorizations :one
-- Open: confirmed, neither used nor expired.
SELECT count(*) FILTER (WHERE user_id = @user_id)::bigint AS of_user, count(*)::bigint AS total
FROM device_authorizations
WHERE device_id IS NULL AND used_at IS NULL AND expires_at > now();

-- name: InsertDeviceAuthorization :exec
INSERT INTO device_authorizations (code_hash, user_id, client, name, scopes, redirect_uri, code_challenge, offline_copy, expires_at)
VALUES (@code_hash, @user_id, @client, @name, @scopes, @redirect_uri, @code_challenge, @offline_copy, now() + interval '60 seconds');

-- name: DeviceAuthorizationUser :one
-- Without a lock: only to learn whose row to lock.
SELECT user_id FROM device_authorizations WHERE code_hash = $1;

-- name: ConsumeDeviceAuthorization :one
UPDATE device_authorizations SET used_at = now()
WHERE code_hash = $1 AND used_at IS NULL AND expires_at > now()
RETURNING user_id, client, name, scopes, redirect_uri, code_challenge, offline_copy;

-- name: DeviceAuthorizationState :one
SELECT used_at, device_id FROM device_authorizations WHERE code_hash = $1;

-- name: SetDeviceAuthorizationDevice :exec
UPDATE device_authorizations SET device_id = @device_id WHERE code_hash = @code_hash;

-- name: InsertDevice :one
INSERT INTO devices (user_id, client, name, scopes, offline_copy, access_hash, access_expires_at, refresh_expires_at)
VALUES (@user_id, @client, @name, @scopes, @offline_copy, @access_hash, now() + interval '15 minutes', now() + interval '60 days')
RETURNING id, created_at, access_expires_at, refresh_expires_at;

-- name: InsertDeviceRefreshToken :exec
INSERT INTO device_refresh_tokens (hash, device_id, expires_at)
VALUES (@hash, @device_id, now() + interval '60 days');

-- name: GetDeviceLogin :one
-- A device works while it is not revoked, its access token and its
-- refresh token have not expired and its user is not locked. Auditors
-- hold no devices; one inserted past the store still opens nothing.
SELECT d.id, d.name, d.client, d.scopes, d.offline_copy, d.last_used_at,
       u.id AS user_id, u.name AS user_name, u.is_admin, u.must_change_password, u.two_factor_enabled, u.group_id,
       u.is_auditor
FROM devices d
JOIN users u ON u.id = d.user_id
WHERE d.access_hash = $1
  AND d.revoked_at IS NULL
  AND d.access_expires_at > now()
  AND d.refresh_expires_at > now()
  AND u.locked_at IS NULL
  AND NOT u.is_auditor;

-- name: GetDeviceByAccessHash :one
-- Only after GetDeviceLogin found nothing: names the device in the audit
-- entry of a refused attempt.
SELECT d.id, d.user_id, u.name AS user_name, d.name, d.revoked_at,
       (d.access_expires_at <= now())::boolean AS expired, u.locked_at, u.is_auditor
FROM devices d JOIN users u ON u.id = d.user_id
WHERE d.access_hash = $1;

-- name: TouchDevice :exec
UPDATE devices SET last_used_at = now()
WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute');

-- name: RefreshTokenDevice :one
-- Without a lock: only to learn which device row to lock.
SELECT device_id FROM device_refresh_tokens WHERE hash = $1;

-- name: LockDevice :one
-- The device row, locked, with its owner's state read without a lock.
SELECT d.id, d.user_id, d.client, d.name, d.scopes, d.revoked_at,
       u.name AS user_name, u.locked_at, u.is_admin, u.is_auditor, u.must_change_password, u.two_factor_enabled
FROM devices d JOIN users u ON u.id = d.user_id
WHERE d.id = $1
FOR UPDATE OF d;

-- name: GetDeviceRefreshToken :one
-- Read again after the device row is locked: this read decides.
SELECT device_id, (expires_at <= now())::boolean AS expired, rotated_at
FROM device_refresh_tokens WHERE hash = $1;

-- name: RotateDeviceRefreshToken :exec
UPDATE device_refresh_tokens SET rotated_at = now() WHERE hash = $1 AND rotated_at IS NULL;

-- name: RenewDeviceTokens :one
UPDATE devices
SET access_hash = @access_hash, access_expires_at = now() + interval '15 minutes',
    refresh_expires_at = now() + interval '60 days', last_used_at = now()
WHERE id = @id
RETURNING refresh_expires_at;

-- name: RevokeDevice :one
-- One device; nothing for one already revoked.
UPDATE devices SET revoked_at = now(), revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
WHERE id = @id AND revoked_at IS NULL
RETURNING id, user_id, name;

-- name: DeviceOfToken :one
-- The device whose current access token, or any refresh token still
-- stored (current or rotated), hashes to hash.
SELECT d.id, d.client FROM devices d WHERE d.access_hash = @hash
UNION ALL
SELECT d.id, d.client FROM device_refresh_tokens t JOIN devices d ON d.id = t.device_id WHERE t.hash = @hash
LIMIT 1;

-- name: GetDeviceOwner :one
SELECT d.id, d.user_id, u.name AS user_name, d.name
FROM devices d JOIN users u ON u.id = d.user_id WHERE d.id = $1;

-- name: RevokeUserDevices :execrows
UPDATE devices
SET revoked_at = now(), revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
WHERE user_id = @user_id AND revoked_at IS NULL AND refresh_expires_at > now();

-- name: DeleteUnexchangedDeviceAuthorizations :execrows
-- Unused rows and rows used up by a failed check alike (device_id NULL);
-- exchanged rows stay so that a reused code is still recognized.
DELETE FROM device_authorizations WHERE user_id = $1 AND device_id IS NULL;

-- name: DeleteExpiredDeviceAuthorizations :execrows
DELETE FROM device_authorizations WHERE expires_at <= now();

-- name: DeleteExpiredDeviceRefreshTokens :execrows
DELETE FROM device_refresh_tokens WHERE expires_at <= now();

-- name: DeleteOldDevices :execrows
-- Revoked and expired devices stay listed for 30 days, as API keys do.
DELETE FROM devices
WHERE revoked_at < now() - interval '30 days'
   OR refresh_expires_at < now() - interval '30 days';

-- name: ListUserDevices :many
-- A user's devices, newest first: active, expired and revoked ones, until
-- housekeeping deletes them 30 days after their end (DeleteOldDevices).
-- state is decided by the database clock, as every device check is.
SELECT id, client, name, scopes, created_at, last_used_at, feed_at, refresh_expires_at, revoked_at,
       (CASE WHEN revoked_at IS NOT NULL THEN 'revoked'
             WHEN refresh_expires_at <= now() THEN 'expired'
             ELSE 'active' END)::text AS state
FROM devices WHERE user_id = $1
ORDER BY created_at DESC, id DESC;

-- name: RevokeOwnedDevice :one
-- One device of owner, not revoked yet; nothing for another user's device.
-- RevokeDevice locks the owner's row and the actor's before it (lock order
-- above).
UPDATE devices d SET revoked_at = now(), revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
FROM users u
WHERE d.id = @id AND d.user_id = @owner AND d.revoked_at IS NULL AND u.id = d.user_id
RETURNING d.id, d.user_id, u.name AS user_name, d.name;
