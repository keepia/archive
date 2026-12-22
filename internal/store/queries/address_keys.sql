-- Envelope address keys (pklnx/archivum#128, part 1): the backfill of the
-- envelopes written before 00058 (job envelope_address_keys) and its
-- status. The writers of new envelopes are in smtp.sql.

-- name: CountEnvelopesWithoutAddressKeys :one
-- The envelopes without keys: counted once, at the backfill's first run.
SELECT count(*)::bigint FROM envelopes WHERE addr_keys IS NULL;

-- name: EnvelopesWithoutAddressKeys :many
-- The next envelopes without keys after a location, in location order,
-- with the store of their location. Read without locks: the batch locks
-- each one and reads it again.
SELECT e.location_id, l.store_id
FROM envelopes e JOIN message_locations l ON l.id = e.location_id
WHERE e.addr_keys IS NULL AND e.location_id > @after_location::bigint
ORDER BY e.location_id
LIMIT @row_limit;

-- name: LockLocationForAddressKeys :one
-- The locks of LockLocationRow (the location, then its message row, FOR
-- SHARE), returning the location's store: the batch checks that it is a
-- store whose account it locked first (LockStoreAccounts).
SELECT l.store_id
FROM (SELECT store_id, message_sha256 FROM message_locations WHERE id = @location_id FOR SHARE) l
JOIN LATERAL (SELECT 1 FROM messages WHERE sha256 = l.message_sha256 AND store_id = l.store_id FOR SHARE) m ON true;

-- name: GetEnvelopeForAddressKeys :one
-- An envelope for the backfill, under the locks of
-- LockLocationForAddressKeys.
SELECT crypt_version, crypt_key_id, mail_from, coalesce(rcpt_to, '{}')::text[] AS rcpt_to, sealed,
       (addr_keys IS NOT NULL)::boolean AS has_keys
FROM envelopes WHERE location_id = @location_id
FOR UPDATE;

-- name: SetEnvelopeAddressKeys :execrows
-- The keys of an envelope written before 00058; a writer that set them
-- first wins.
UPDATE envelopes SET addr_keys = @addr_keys::text[]
WHERE location_id = @location_id AND addr_keys IS NULL;

-- name: AddressKeysJob :many
-- The backfill's job row, if any: its state and its payload (the cursor
-- with the estimate of the envelopes left).
SELECT state, payload FROM jobs WHERE kind = 'envelope_address_keys' AND key = 'all';
