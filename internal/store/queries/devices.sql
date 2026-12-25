-- Device sign-in for native clients (pklnx/archivum#184). Every path that
-- changes a user's devices or sign-ins takes the user row first (lockUser),
-- then authorization or device rows; a refresh locks only its device row.
-- A change by another user also locks the actor's row FOR KEY SHARE, in
-- the users lock order (store.lockOwnerAndActor), before any device row.
-- The lifetimes (access token 15 minutes, refresh token 60 days, code 60
-- seconds) are the constants of devices.go.
--
-- A locking reason (pklnx/archivum#283): the app locks its offline copy
-- instead of deleting it. deviceRevocation (devices.go) decides which
-- reasons these are; the condition below repeats it in OverruleDeviceLock,
-- OverruleDeviceLocks and ListUserDevices, and TestDeviceRevocationSQL
-- compares them.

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
-- replaces: the refresh token presented for it; NULL at a sign-in.
INSERT INTO device_refresh_tokens (hash, device_id, replaces, expires_at)
VALUES (@hash, @device_id, sqlc.narg(replaces), now() + interval '60 days');

-- name: GetDeviceLogin :one
-- A device works while it is not revoked, its access token and its
-- refresh token have not expired and its user is not locked. Auditors
-- hold no devices; one inserted past the store still opens nothing.
SELECT d.id, d.name, d.client, d.scopes, d.offline_copy, d.last_used_at, d.access_unused,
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

-- name: MarkDeviceAccessUsed :execrows
-- The access token was presented: the refresh token it replaced is not
-- accepted again. It waits for a refresh that holds the row; 0 rows: that
-- refresh dropped this token.
UPDATE devices SET access_unused = false WHERE access_hash = $1;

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
SELECT d.id, d.user_id, d.client, d.name, d.scopes, d.revoked_at, d.revoked_by, d.revoke_reason, d.access_unused,
       u.name AS user_name, u.locked_at, u.is_admin, u.is_auditor, u.must_change_password, u.two_factor_enabled
FROM devices d JOIN users u ON u.id = d.user_id
WHERE d.id = $1
FOR UPDATE OF d;

-- name: GetDeviceRefreshToken :one
-- Read again after the device row is locked: this read decides.
-- replaced_by_current: the device's current token was issued for this one.
SELECT t.device_id, (t.expires_at <= now())::boolean AS expired, t.rotated_at,
       EXISTS (SELECT 1 FROM device_refresh_tokens c
               WHERE c.device_id = t.device_id AND c.rotated_at IS NULL AND c.replaces = t.hash) AS replaced_by_current
FROM device_refresh_tokens t WHERE t.hash = $1;

-- name: RotateDeviceRefreshToken :exec
-- The device's current token: the one presented, or the unused one that a
-- repeated refresh drops.
UPDATE device_refresh_tokens SET rotated_at = now() WHERE device_id = $1 AND rotated_at IS NULL;

-- name: RemovedUserToken :one
-- A refresh token of a user who was removed.
SELECT EXISTS (SELECT 1 FROM removed_user_tokens WHERE hash = $1 AND expires_at > now());

-- name: LockUserDevices :exec
-- A user's device rows, under the user's row: a refresh that runs has ended.
SELECT id FROM devices WHERE user_id = $1 ORDER BY id FOR UPDATE;

-- name: KeepRemovedUserTokens :exec
-- Before a user is deleted: the hashes of their refresh tokens that have
-- not expired, without the user or the device.
INSERT INTO removed_user_tokens (hash, expires_at)
SELECT t.hash, t.expires_at FROM device_refresh_tokens t JOIN devices d ON d.id = t.device_id
WHERE d.user_id = $1 AND t.expires_at > now();

-- name: RenewDeviceTokens :one
UPDATE devices
SET access_hash = @access_hash, access_unused = true, access_expires_at = now() + interval '15 minutes',
    refresh_expires_at = now() + interval '60 days', last_used_at = now()
WHERE id = @id
RETURNING refresh_expires_at;

-- name: RevokeDevice :one
-- One device; nothing for one already revoked.
UPDATE devices SET revoked_at = now(), revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
WHERE id = @id AND revoked_at IS NULL
RETURNING id;

-- name: OverruleDeviceLock :one
-- A revoked device of owner whose offline copy is locked and can still be
-- deleted: a deleting reason replaces the locking one, revoked_at stays.
UPDATE devices d SET revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
FROM users u
WHERE d.id = @id AND d.user_id = @owner AND u.id = d.user_id AND d.revoked_at IS NOT NULL
  AND (d.revoke_reason IN ('password_change', '2fa_disable', 'refresh_reuse', 'code_reuse')
       OR (d.revoke_reason = 'passkey_removed' AND d.revoked_by = d.user_id))
  AND d.offline_copy AND d.refresh_expires_at > now()
RETURNING d.id, d.user_id, u.name AS user_name, d.name;

-- name: OverruleDeviceLocks :many
-- The same for all revoked devices of a user, with or without a copy; one
-- row per device, saying whether its copy was locked. Not once the refresh
-- token has expired: the app cannot learn of the deletion any more.
UPDATE devices SET revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
WHERE user_id = @user_id AND revoked_at IS NOT NULL
  AND (revoke_reason IN ('password_change', '2fa_disable', 'refresh_reuse', 'code_reuse')
       OR (revoke_reason = 'passkey_removed' AND revoked_by = user_id))
  AND refresh_expires_at > now()
RETURNING offline_copy AS copy_locked;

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

-- name: DeleteExpiredRemovedUserTokens :execrows
DELETE FROM removed_user_tokens WHERE expires_at <= now();

-- name: DeleteOldDevices :execrows
-- 30 days after their end, as API keys; a revoked device not before its
-- refresh token has expired too, so that its app still learns the reason.
DELETE FROM devices
WHERE (revoked_at < now() - interval '30 days' AND refresh_expires_at <= now())
   OR refresh_expires_at < now() - interval '30 days';

-- name: ListUserDevices :many
-- A user's devices, newest first: active ones, expired and revoked ones for
-- 30 days after their end, and a revoked one whose offline copy is locked
-- or to be deleted until its refresh token has expired. state is decided by
-- the database clock, as every device check is.
-- copy_locked: a deletion of the copy can still be requested.
-- copy_deletion_requested: the app was to delete the copy at its next
-- connection; not when the app signed itself out.
SELECT id, client, name, scopes, created_at, last_used_at, feed_at, refresh_expires_at, revoked_at,
       (CASE WHEN revoked_at IS NOT NULL THEN 'revoked'
             WHEN refresh_expires_at <= now() THEN 'expired'
             ELSE 'active' END)::text AS state,
       (offline_copy AND locks AND refresh_expires_at > now())::boolean AS copy_locked,
       (offline_copy AND revoked_at IS NOT NULL AND NOT locks AND revoke_reason <> 'device'
        AND refresh_expires_at > revoked_at)::boolean AS copy_deletion_requested
FROM (SELECT devices.*, coalesce(revoke_reason IN ('password_change', '2fa_disable', 'refresh_reuse', 'code_reuse')
                                 OR (revoke_reason = 'passkey_removed' AND revoked_by = user_id), false) AS locks
      FROM devices WHERE user_id = $1) d
WHERE revoked_at IS NULL OR revoked_at >= now() - interval '30 days'
   OR (offline_copy AND revoke_reason <> 'device' AND refresh_expires_at > now())
ORDER BY created_at DESC, id DESC;

-- name: RevokeOwnedDevice :one
-- One device of owner, not revoked yet; nothing for another user's device.
-- RevokeDevice locks the owner's row and the actor's before it (lock order
-- above).
UPDATE devices d SET revoked_at = now(), revoked_by = sqlc.narg(revoked_by), revoke_reason = @reason
FROM users u
WHERE d.id = @id AND d.user_id = @owner AND d.revoked_at IS NULL AND u.id = d.user_id
RETURNING d.id, d.user_id, u.name AS user_name, d.name;
