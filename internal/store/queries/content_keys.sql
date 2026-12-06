-- name: LockContentKeys :exec
-- Serializes the writers of content_keys (create, rewrap, retire) with
-- each other; readers are not held up.
LOCK TABLE content_keys IN SHARE ROW EXCLUSIVE MODE;

-- name: LiveContentKeys :many
-- The content keys that are not retired, oldest first; the last is current.
SELECT id, data_key_id::bigint AS data_key_id, wrapped::bytea AS wrapped, created_at
FROM content_keys WHERE retired_at IS NULL ORDER BY id;

-- name: NextContentKeyID :one
SELECT (coalesce(max(id), 0) + 1)::integer AS id FROM content_keys;

-- name: InsertContentKey :exec
INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (@id, @data_key_id::bigint, @wrapped::bytea);

-- name: RewrapContentKey :execrows
UPDATE content_keys SET data_key_id = @data_key_id::bigint, wrapped = @wrapped::bytea
WHERE id = @id AND retired_at IS NULL;

-- name: RetireContentKeys :execrows
UPDATE content_keys SET retired_at = now(), wrapped = NULL, data_key_id = NULL WHERE retired_at IS NULL;

-- name: ContentEncryptedAccounts :many
-- The accounts whose content encryption is not off, with their owners.
SELECT a.id, a.name, a.content_encryption, u.name AS owner
FROM accounts a LEFT JOIN users u ON u.id = a.owner_id
WHERE a.content_encryption <> 'off'
ORDER BY u.name NULLS FIRST, a.name;

-- name: SealedContentTables :many
-- The tables that hold a sealed value; each probe uses its partial index.
SELECT t FROM (
    SELECT 'messages'::text AS t WHERE EXISTS (SELECT 1 FROM messages WHERE crypt_version > 0)
    UNION ALL
    SELECT 'attachment_texts' WHERE EXISTS (SELECT 1 FROM attachment_texts WHERE crypt_version > 0)
    UNION ALL
    SELECT 'envelopes' WHERE EXISTS (SELECT 1 FROM envelopes WHERE crypt_version > 0)
) x;
