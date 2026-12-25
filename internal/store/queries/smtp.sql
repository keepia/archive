-- name: InsertSMTPAddress :execrows
INSERT INTO smtp_addresses (address, account_id) VALUES ($1, $2)
ON CONFLICT (address) DO NOTHING;

-- name: DeleteSMTPAddress :execrows
DELETE FROM smtp_addresses WHERE address = $1 AND account_id = $2;

-- name: DeleteAccountSMTPAddresses :exec
DELETE FROM smtp_addresses WHERE account_id = $1;

-- name: ListSMTPAddresses :many
SELECT address, account_id FROM smtp_addresses ORDER BY account_id, address;

-- name: AccountSMTPAddresses :many
SELECT address FROM smtp_addresses WHERE account_id = $1 ORDER BY address;

-- name: LookupSMTPAddress :one
-- With the owner's customer group (NULL without an owner), for the storage
-- gate at RCPT (#397): no query of its own.
SELECT a.id, a.enabled, (a.removed_at IS NOT NULL)::boolean AS removed, o.group_id
FROM smtp_addresses s JOIN accounts a ON a.id = s.account_id
LEFT JOIN users o ON o.id = a.owner_id
WHERE s.address = $1;

-- name: ShareAccount :one
-- Blocks removal and other changes of the account until the transaction ends.
SELECT kind, enabled, (removed_at IS NOT NULL)::boolean AS removed FROM accounts WHERE id = $1 FOR SHARE;

-- name: LockFolder :one
-- Serializes the receptions of one folder: UIDs and the check for an
-- existing location must not race.
SELECT id, uidvalidity FROM folders WHERE account_id = $1 AND name = $2 FOR UPDATE;

-- name: LockFolderByID :one
-- LockFolder by ID, for a fill's batch.
SELECT id, uidvalidity, last_uid FROM folders WHERE id = $1 FOR UPDATE;

-- name: CreateSMTPFolder :one
INSERT INTO folders (account_id, name, uidvalidity) VALUES ($1, $2, $3)
RETURNING id;

-- name: FindReceivedLocation :one
-- The location of a message already received over SMTP into the folder,
-- with its envelope: the first one, if there are several. A location a fill
-- imported has no envelope and does not count. The scan of
-- LocationsInFolder; the OFFSET 0 in e keeps the envelope a primary key
-- lookup per location found. Runs in folderLookup.
SELECT l.id, l.uid, l.store_id
FROM (
    SELECT ml.id, ml.uid, ml.store_id FROM message_locations ml
    WHERE ml.folder_id = ANY (ARRAY(SELECT @folder_id::bigint))
      AND ml.message_sha256 = ANY (ARRAY(SELECT @sha256::bpchar))
    ORDER BY ml.folder_id, ml.message_sha256
    OFFSET 0
) l
CROSS JOIN LATERAL (
    SELECT e.location_id FROM envelopes e WHERE e.location_id = l.id OFFSET 0
) e
ORDER BY l.id
LIMIT 1;

-- name: NextUID :one
UPDATE folders SET last_uid = last_uid + 1, last_synced_at = now() WHERE id = $1
RETURNING last_uid;

-- name: AllocateUIDs :one
-- Reserves @n UIDs of a folder for a fill's batch and returns the last
-- one; the caller holds the folder row lock (LockFolder). It leaves
-- last_synced_at alone: LastReceived reads it as the last SMTP delivery.
UPDATE folders SET last_uid = last_uid + @n::bigint WHERE id = @id
RETURNING last_uid;

-- name: InsertFilledLocation :exec
-- A location a fill or an import of files added to the journal folder: no
-- ON CONFLICT, the UIDs come from AllocateUIDs under the folder row lock.
-- It names its fill or its import; the other is NULL.
INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid, flags, internal_date, fill_id, import_id, attachment_text_ok)
VALUES (@store_id, @message_sha256, @folder_id, @uidvalidity, @uid, @flags, @internal_date, @fill_id, @import_id, @attachment_text_ok);

-- name: InsertSMTPImport :one
-- A run of `import --journal` into an smtp account.
INSERT INTO smtp_imports (account_id, label, format, source)
VALUES (@account_id, @label, @format, @source)
RETURNING id, created_at;

-- name: TouchReceivedFolder :exec
UPDATE folders SET last_synced_at = now() WHERE id = $1;

-- name: InsertReceivedLocation :one
INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok)
VALUES (@store_id, @message_sha256, @folder_id, @uidvalidity, @uid, @internal_date, @attachment_text_ok)
RETURNING id;

-- name: InsertEnvelope :exec
-- A plaintext envelope. Its columns are NULL only in the sealed form
-- (#22), which this does not write. addr_keys: the addresses
-- (store.EnvelopeAddressKeys, pklnx/archivum#128).
INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, client_ip, helo, addr_keys)
VALUES (@location_id, @mail_from::text, @rcpt_to::text[], @rcpt_text::text, @received_at, @client_ip, @helo, @addr_keys::text[]);

-- name: SetEnvelopeRecipients :exec
-- The recipients of a plaintext envelope; the caller holds the location
-- and its row (LockLocationRow).
UPDATE envelopes SET rcpt_to = @rcpt_to::text[], rcpt_text = @rcpt_text::text, addr_keys = @addr_keys::text[]
WHERE location_id = @location_id AND crypt_version = 0;

-- name: InsertSealedEnvelope :exec
-- A sealed envelope (#22): MAIL FROM, RCPT TO and HELO in sealed, the
-- keyed tokens of the recipients and the tags of its addresses
-- (addr_keys); its location's row is sealed.
INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, client_ip, helo,
                       crypt_version, crypt_key_id, sealed, rcpt_tokens, addr_keys)
VALUES (@location_id, NULL, NULL, NULL, @received_at, @client_ip, '', 1, @crypt_key_id, @sealed, array_to_tsvector(@rcpt_tokens::text[]),
        @addr_keys::text[]);

-- name: SetSealedEnvelope :exec
-- An envelope written again in the sealed form: merged recipients, or a
-- plaintext envelope whose row is sealed by now. The caller holds the
-- location and its row (LockLocationRow).
UPDATE envelopes
SET mail_from = NULL, rcpt_to = NULL, rcpt_text = NULL, helo = '',
    crypt_version = 1, crypt_key_id = @crypt_key_id, sealed = @sealed, rcpt_tokens = array_to_tsvector(@rcpt_tokens::text[]),
    addr_keys = @addr_keys::text[]
WHERE location_id = @location_id;

-- name: SetPlainEnvelope :exec
-- An envelope written again in the plaintext form, as its row is.
UPDATE envelopes
SET mail_from = @mail_from::text, rcpt_to = @rcpt_to::text[], rcpt_text = @rcpt_text::text, helo = @helo,
    crypt_version = 0, crypt_key_id = NULL, sealed = NULL, rcpt_tokens = NULL, addr_keys = @addr_keys::text[]
WHERE location_id = @location_id;

-- name: LockLocationRow :one
-- Before an envelope is read or written: the location FOR SHARE (the lock
-- the envelope trigger takes, here before the envelope's), then the
-- message row it is on FOR SHARE, whose form the envelope takes (#22). A
-- conversion of the row (FOR UPDATE) either ends before, and its form is
-- read here, or waits until the envelope is written. The caller locked
-- the account of the location's store first (LockStoreAccounts).
SELECT m.crypt_version
FROM (SELECT store_id, message_sha256 FROM message_locations WHERE id = @location_id FOR SHARE) l
JOIN LATERAL (SELECT crypt_version FROM messages WHERE sha256 = l.message_sha256 AND store_id = l.store_id FOR SHARE) m ON true;

-- name: GetEnvelopeForUpdate :one
-- The envelope of a location, under the locks of LockLocationRow.
SELECT crypt_version, mail_from, rcpt_to, helo, sealed FROM envelopes WHERE location_id = @location_id FOR UPDATE;

-- name: LastReceived :many
-- When each SMTP account last accepted a message: its journal folder is
-- touched on every accepted transaction, and only then.
SELECT f.account_id, f.last_synced_at
FROM folders f JOIN accounts a ON a.id = f.account_id
WHERE a.kind = 'smtp' AND f.name = @folder AND f.last_synced_at IS NOT NULL;

-- name: BumpAccountVersion :execrows
UPDATE accounts SET version = version + 1, updated_at = now() WHERE id = $1;

-- name: LockBlobsShared :exec
-- The blob lock, shared, until the transaction ends: verify, which holds it
-- exclusive while it moves orphans, waits for the commit.
SELECT pg_advisory_xact_lock_shared(@class::int, 0);

-- name: TryLockBlobsShared :one
-- LockBlobsShared without waiting: false while verify, a deletion batch,
-- the sweep or a purge holds the blob lock exclusively.
SELECT pg_try_advisory_xact_lock_shared(@class::int, 0)::boolean AS locked;
