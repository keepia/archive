-- +goose Up

-- Envelope address keys (pklnx/archivum#128, part 1): the whole addresses
-- of an envelope's MAIL FROM and recipients, trimmed, lower-cased in
-- ASCII, without duplicates and sorted (store.EnvelopeAddressKeys). A
-- plaintext envelope holds the addresses, a sealed one (crypt_version 1)
-- their keyed tags under the content key it is sealed with (32 hex
-- digits, contentcrypt.Indexer.AddressTag). See
-- docs/development/architecture.md, "Envelope address keys".
--
-- The column is nullable, so adding it rewrites no row; envelopes written
-- before get their keys from the job envelope_address_keys, queued below.
-- ADD COLUMN locks the envelopes (ACCESS EXCLUSIVE) until the migration
-- commits: deliveries and every read of envelopes wait. Stop web and
-- worker before (docs/guide/operations.md, "One-time steps"): the NOT
-- VALID checks below hold for every row written from now on, so a process
-- of the old version fails every envelope it writes.
ALTER TABLE envelopes ADD COLUMN addr_keys TEXT[];

-- Every new or rewritten envelope carries its keys, without NULL entries;
-- rows written before are not checked until the backfill filled them in
-- (a later release may VALIDATE both checks).
ALTER TABLE envelopes ADD CONSTRAINT envelopes_addr_keys_set
    CHECK (addr_keys IS NOT NULL AND array_position(addr_keys, NULL) IS NULL) NOT VALID;

-- A sealed envelope never holds a plaintext address: its keys are tags.
ALTER TABLE envelopes ADD CONSTRAINT envelopes_addr_keys_form CHECK (
    crypt_version = 0 OR addr_keys IS NULL
    OR array_to_string(addr_keys, ',') ~ '^([0-9a-f]{32}(,[0-9a-f]{32})*)?$') NOT VALID;

-- The envelopes that name an address. Built in one pass over the table,
-- which indexes no row yet (every addr_keys is NULL here).
CREATE INDEX envelopes_addr_keys_idx ON envelopes USING gin (addr_keys) WHERE addr_keys IS NOT NULL;

-- The backfill, when there are envelopes. serve and worker queue a failed
-- one again at start; (kind, key) keeps it one job. Its payload is its
-- cursor: {"after": <location_id>, "left": <envelopes left, an estimate>,
-- "skipped": <sealed envelopes that did not open>}.
INSERT INTO jobs (kind, key, priority, max_attempts)
SELECT 'envelope_address_keys', 'all', 100, 100
WHERE EXISTS (SELECT 1 FROM envelopes)
ON CONFLICT (kind, key) DO NOTHING;

-- +goose Down

-- The keys go; nothing else depended on them.
DELETE FROM jobs WHERE kind = 'envelope_address_keys';
DROP INDEX envelopes_addr_keys_idx;
ALTER TABLE envelopes DROP CONSTRAINT envelopes_addr_keys_form;
ALTER TABLE envelopes DROP CONSTRAINT envelopes_addr_keys_set;
ALTER TABLE envelopes DROP COLUMN addr_keys;
