-- Content encryption: the rights, the group settings and the reseal
-- (#22, part 3b; pklnx/archivum#110).

-- name: AccountOwnerForSwitch :one
-- The owner of an account a switch holds FOR UPDATE (LockAccountContent),
-- read after that lock in its own statement: an adoption that committed
-- meanwhile is seen.
SELECT owner_id FROM accounts WHERE id = @id;

-- name: OwnerGroupForShare :one
-- The owner's users row FOR SHARE, before the group (the order of
-- account_store_for): a move of the owner to another group waits for the
-- switch, and a switch waits for a move in flight and reads the new group.
SELECT group_id FROM users WHERE id = @id FOR SHARE;

-- name: GroupEncryptionForShare :one
-- The group's encryption settings FOR SHARE: store.SetGroupEncryption's
-- FOR UPDATE waits for the switch, and a switch waits for a lock set in
-- flight and then reads it.
SELECT id, name, encryption_default, encryption_locked FROM customer_groups WHERE id = @id FOR SHARE;

-- name: AccountEncryptionLock :one
-- Whether switching an account off is refused by its owner's group, read
-- without a lock (the API's answer before the step-up; the switch reads
-- it again under its locks). No row for an account without an owner.
SELECT g.id, g.name, g.encryption_locked
FROM accounts a JOIN users u ON u.id = a.owner_id JOIN customer_groups g ON g.id = u.group_id
WHERE a.id = @id;

-- name: NewAccountEncryption :one
-- The content encryption a new account's insert left (accounts_store_insert
-- sets it "on" for a group's encryption default), read in the insert's
-- transaction.
SELECT content_encryption FROM accounts WHERE id = @id;

-- name: SetGroupEncryptionDefault :execrows
UPDATE customer_groups SET encryption_default = @encryption_default::boolean WHERE id = @id;

-- name: SetGroupEncryptionLocked :execrows
UPDATE customer_groups SET encryption_locked = @encryption_locked::boolean WHERE id = @id;

-- name: SetGroupNoOfflineCopies :execrows
UPDATE customer_groups SET no_offline_copies = @no_offline_copies::boolean WHERE id = @id;

-- name: GroupDisablingAccounts :many
-- The accounts of the group's users whose switch off is running, which a
-- lock set now does not stop.
SELECT a.name, u.name AS owner
FROM accounts a JOIN users u ON u.id = a.owner_id
WHERE u.group_id = @group_id AND a.content_encryption = 'disabling'
ORDER BY u.name, a.name;

-- name: GroupsWithEncryptionDefault :many
-- The groups whose encryption default is on (`encryption disable`
-- refuses while one is).
SELECT name FROM customer_groups WHERE encryption_default ORDER BY lower(name), id;

-- name: OwnedAccountsEncryption :many
-- The content encryption of a user's accounts for GET /api/accounts: the
-- state, whether the account writes into a store of its own, whether its
-- group locks switching off, and its open run, if any.
SELECT a.id, a.content_encryption, coalesce(s.account_id = a.id, false)::boolean AS own_store,
       coalesce(g.encryption_locked, false)::boolean AS locked,
       r.direction, r.rows_total, r.rows_done, r.waiting, r.waiting_rows
FROM accounts a
JOIN message_stores s ON s.id = a.store_id
LEFT JOIN users u ON u.id = a.owner_id
LEFT JOIN customer_groups g ON g.id = u.group_id
LEFT JOIN content_crypt_runs r ON r.account_id = a.id AND r.finished_at IS NULL
WHERE a.owner_id = @owner_id;

-- name: AccountsForReseal :many
-- The accounts whose rows are sealed or being sealed (on or enabling),
-- locked FOR UPDATE in id order, for the reseal `encryption rekey` queues.
SELECT id, content_encryption FROM accounts WHERE content_encryption IN ('on', 'enabling') ORDER BY id FOR UPDATE;

-- name: ContentKeyInUse :one
-- Whether any row names the content key; each probe uses the partial
-- index on crypt_key_id.
SELECT (EXISTS (SELECT 1 FROM messages m WHERE m.crypt_version > 0 AND m.crypt_key_id = @key_id::smallint)
    OR EXISTS (SELECT 1 FROM attachment_texts t WHERE t.crypt_version > 0 AND t.crypt_key_id = @key_id::smallint)
    OR EXISTS (SELECT 1 FROM envelopes e WHERE e.crypt_version > 0 AND e.crypt_key_id = @key_id::smallint))::boolean AS in_use;

-- name: RetireContentKey :execrows
UPDATE content_keys SET retired_at = now(), wrapped = NULL, data_key_id = NULL WHERE id = @id AND retired_at IS NULL;

-- name: LockContentForm :exec
-- The conversion of a batch takes the content form lock exclusively in its
-- transaction, after waiting for it in a transaction of its own
-- (TryLockContentForm): a legal hold matching holds it shared on its own
-- connection for its whole run, so no row changes form during a matching.
SELECT pg_advisory_xact_lock(@class::int, 0);

-- name: TryLockContentForm :one
SELECT pg_try_advisory_xact_lock(@class::int, 0)::boolean AS locked;
