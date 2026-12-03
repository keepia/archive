-- +goose Up
-- Post-quantum attestations (keepia/archive#36, part 1). A format 2
-- attestation is signed with Ed25519 and ML-DSA-65 over the same text
-- (internal/attest): alg names the algorithms, pq_public_key is base64 of
-- the 1952-byte ML-DSA-65 public key and pq_signature base64 of the
-- 3309-byte signature. Format 1 rows, all rows before this migration
-- included, have none of them.
--
-- A constant default needs no table rewrite, and the append-only row
-- triggers of 00019 do not fire on ALTER. While this migration is
-- pending, `status` still shows the newest attestation (through a query
-- of older columns only, LastAttestationSummary), and `backup` still runs,
-- with a warning that it wrote no attestation before the dump.
ALTER TABLE attestations
    ADD COLUMN format        SMALLINT NOT NULL DEFAULT 1,
    ADD COLUMN alg           TEXT,
    ADD COLUMN pq_public_key TEXT,
    ADD COLUMN pq_signature  TEXT,
    ADD CONSTRAINT attestations_format_check CHECK (
        (format = 1 AND alg IS NULL AND pq_public_key IS NULL AND pq_signature IS NULL)
        OR (format = 2 AND alg IS NOT NULL AND pq_public_key IS NOT NULL AND pq_signature IS NOT NULL));

-- +goose Down
-- Dropping the columns makes format 2 attestations unverifiable; refuse
-- while any exist (goose then keeps everything).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM attestations WHERE format = 2) THEN
        RAISE EXCEPTION 'post-quantum (format 2) attestations exist; rolling back would make them unverifiable';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE attestations
    DROP CONSTRAINT attestations_format_check,
    DROP COLUMN pq_signature,
    DROP COLUMN pq_public_key,
    DROP COLUMN alg,
    DROP COLUMN format;
