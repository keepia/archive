-- +goose Up

-- Message stores (keepia/archive#35, part 1): every message row and file
-- gets an owner, a message store, and rows are keyed by (store_id, sha256)
-- instead of sha256. This migration only moves the keys: every existing
-- row goes into store 0, the legacy store, and nothing changes behaviour.
-- The stores of accounts and customer groups, and the writes into them,
-- come with part 2. See docs/development/architecture.md, "Message
-- stores".
--
-- Writers and readers of the tables below wait until the migration ends
-- (ACCESS EXCLUSIVE, for the key changes): the index builds and the
-- validation of the foreign keys read messages twice and
-- message_locations once. docs/guide/operations.md, "One-time steps",
-- gives the measured time and says to stop web and worker first.
LOCK TABLE messages, message_locations, attachment_texts, attachment_index_state, jobs,
    deletion_candidates, blob_removals, deleted_messages, deletion_marks IN ACCESS EXCLUSIVE MODE;

-- A store holds message rows and their files. Store 0 is the legacy
-- store, with neither a group nor an account; later stores belong to one
-- customer group (group_id) or one account (account_id). No foreign
-- keys, as audit_log.group_id: a store outlives a group or an account
-- that goes. Rows are never changed or deleted.
CREATE TABLE message_stores (
    id         BIGINT      PRIMARY KEY CHECK (id >= 0),
    group_id   BIGINT,
    account_id BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (CASE WHEN id = 0 THEN group_id IS NULL AND account_id IS NULL
                ELSE (group_id IS NULL) <> (account_id IS NULL) END)
);
CREATE SEQUENCE message_stores_id_seq START 1 OWNED BY message_stores.id;
ALTER TABLE message_stores ALTER COLUMN id SET DEFAULT nextval('message_stores_id_seq');
INSERT INTO message_stores (id) VALUES (0);
CREATE TRIGGER message_stores_append_only BEFORE UPDATE OR DELETE ON message_stores
    FOR EACH ROW EXECUTE FUNCTION refuse_change();
CREATE TRIGGER message_stores_no_truncate BEFORE TRUNCATE ON message_stores
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();

-- The store of every row. A constant default changes only the catalog
-- (no table rewrite): every existing row is in store 0. jobs.store_id is
-- the store of message_sha256, 0 for a job without a message.
-- deleted_messages and deletion_marks are append-only records: their
-- rows written before keep NULL.
ALTER TABLE messages ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE message_locations ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE attachment_texts ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE attachment_index_state ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deletion_candidates ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE blob_removals ADD COLUMN store_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deleted_messages ADD COLUMN store_id BIGINT;
ALTER TABLE deletion_marks ADD COLUMN store_id BIGINT;

-- The foreign keys to messages (sha256) go before its primary key.
ALTER TABLE message_locations DROP CONSTRAINT message_locations_message_sha256_fkey;
ALTER TABLE attachment_texts DROP CONSTRAINT attachment_texts_message_sha256_fkey;
ALTER TABLE attachment_index_state DROP CONSTRAINT attachment_index_state_message_sha256_fkey;
ALTER TABLE jobs DROP CONSTRAINT jobs_message_sha256_fkey;

-- The primary key of messages is (sha256, store_id): the identity of a
-- row is the pair, and the hash comes first, so that a lookup by hash
-- alone (the web API's identifier, the collapse of a user's view) and the
-- batch walkers' cursor (sha256, store_id) use it as they used the old
-- key. The foreign keys below name (store_id, sha256); PostgreSQL matches
-- them to this key whatever the column order.
CREATE UNIQUE INDEX messages_store_key ON messages (sha256, store_id);
ALTER TABLE messages DROP CONSTRAINT messages_pkey;
ALTER TABLE messages ADD CONSTRAINT messages_pkey PRIMARY KEY USING INDEX messages_store_key;
ALTER TABLE messages ADD CONSTRAINT messages_store_id_fkey FOREIGN KEY (store_id)
    REFERENCES message_stores (id) ON DELETE RESTRICT NOT VALID;
ALTER TABLE messages VALIDATE CONSTRAINT messages_store_id_fkey;

-- The keys of the dependent tables gain the store.
-- The squawk-ignore lines below and at the two index drops further down:
-- the LOCK TABLE at the top already holds these tables ACCESS EXCLUSIVE
-- until the migration ends, DROP INDEX CONCURRENTLY is not possible in
-- goose's transaction, and operations.md, "One-time steps", says to stop
-- web and worker first (review gate: not affected).
ALTER TABLE attachment_texts DROP CONSTRAINT attachment_texts_pkey;
-- squawk-ignore adding-serial-primary-key-field
ALTER TABLE attachment_texts ADD PRIMARY KEY (message_sha256, store_id, part_index);
ALTER TABLE attachment_index_state DROP CONSTRAINT attachment_index_state_pkey;
-- squawk-ignore adding-serial-primary-key-field
ALTER TABLE attachment_index_state ADD PRIMARY KEY (message_sha256, store_id);
ALTER TABLE deletion_candidates DROP CONSTRAINT deletion_candidates_pkey;
-- squawk-ignore adding-serial-primary-key-field
ALTER TABLE deletion_candidates ADD PRIMARY KEY (run_id, message_sha256, store_id);
-- squawk-ignore require-concurrent-index-deletion
DROP INDEX deletion_candidates_pending_idx;
CREATE INDEX deletion_candidates_pending_idx ON deletion_candidates (run_id, message_sha256, store_id) WHERE state = 'pending';
ALTER TABLE blob_removals DROP CONSTRAINT blob_removals_pkey;
-- squawk-ignore adding-serial-primary-key-field
ALTER TABLE blob_removals ADD PRIMARY KEY (sha256, store_id);

-- Composite foreign keys. ON UPDATE CASCADE: a row that moves to another
-- store (only the storage separation of part 3 does that) takes its
-- dependants along. NOT VALID, then VALIDATE: one scan each, without a
-- second lock level.
ALTER TABLE message_locations ADD CONSTRAINT message_locations_message_fkey
    FOREIGN KEY (store_id, message_sha256) REFERENCES messages (store_id, sha256)
    ON DELETE RESTRICT ON UPDATE CASCADE NOT VALID;
ALTER TABLE attachment_texts ADD CONSTRAINT attachment_texts_message_fkey
    FOREIGN KEY (store_id, message_sha256) REFERENCES messages (store_id, sha256)
    ON DELETE CASCADE ON UPDATE CASCADE NOT VALID;
ALTER TABLE attachment_index_state ADD CONSTRAINT attachment_index_state_message_fkey
    FOREIGN KEY (store_id, message_sha256) REFERENCES messages (store_id, sha256)
    ON DELETE CASCADE ON UPDATE CASCADE NOT VALID;
ALTER TABLE jobs ADD CONSTRAINT jobs_message_fkey
    FOREIGN KEY (store_id, message_sha256) REFERENCES messages (store_id, sha256)
    ON DELETE CASCADE ON UPDATE CASCADE NOT VALID;
ALTER TABLE message_locations VALIDATE CONSTRAINT message_locations_message_fkey;
ALTER TABLE attachment_texts VALIDATE CONSTRAINT attachment_texts_message_fkey;
ALTER TABLE attachment_index_state VALIDATE CONSTRAINT attachment_index_state_message_fkey;
ALTER TABLE jobs VALIDATE CONSTRAINT jobs_message_fkey;

-- The storage snapshot's covering index, per store. The two index drops
-- run under the lock of the LOCK TABLE at the top (squawk-ignore: see the
-- keys of the dependent tables above).
-- squawk-ignore require-concurrent-index-deletion
DROP INDEX messages_sha_size_idx;
CREATE INDEX messages_sha_size_idx ON messages (store_id, sha256) INCLUDE (size);
-- The locations that do not show their attachment text yet, with the
-- store for the repair's cursor (message_sha256, store_id).
-- squawk-ignore require-concurrent-index-deletion
DROP INDEX message_locations_attachment_pending_idx;
CREATE INDEX message_locations_attachment_pending_idx ON message_locations (message_sha256, store_id) WHERE NOT attachment_text_ok;

-- The key of a message job names the copy: the hash for store 0, so that
-- the jobs queued before this migration keep their keys, and
-- s<store>/<sha256> otherwise. store.messageJobKey is the same rule in Go.
-- +goose StatementBegin
CREATE FUNCTION message_job_key(store_id bigint, sha256 bpchar) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT CASE WHEN $1 = 0 THEN $2::text ELSE 's' || $1::text || '/' || $2::text END
$$;
-- +goose StatementEnd

-- The retention guard reads the location's own row: with two copies of a
-- hash, a lookup by hash alone finds two rows (TOO_MANY_ROWS). Otherwise
-- the live definition of 00030.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION message_locations_retention_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    m       messages%ROWTYPE;
    purging text := nullif(current_setting('mail_archive.purge_account', true), '');
    until   timestamptz;
BEGIN
    SELECT * INTO STRICT m FROM messages WHERE sha256 = OLD.message_sha256 AND store_id = OLD.store_id;
    IF location_held(OLD.message_sha256, OLD.folder_id, m.sent_at, OLD.internal_date) THEN
        RAISE EXCEPTION 'location % of message % is still retained or on legal hold', OLD.id, OLD.message_sha256
            USING ERRCODE = 'restrict_violation';
    END IF;
    until := location_retain_until(OLD.folder_id, m.sent_at, OLD.internal_date, m.created_at);
    IF until > now() AND NOT (
        purging IS NOT NULL
        AND until = 'infinity'
        AND EXISTS (SELECT 1 FROM folders f JOIN accounts a ON a.id = f.account_id
                    WHERE f.id = OLD.folder_id AND a.id::text = purging AND a.removed_at IS NOT NULL)
        AND EXISTS (SELECT 1 FROM account_purges p
                    WHERE p.account_id::text = purging AND p.state = 'confirmed'))
    THEN
        RAISE EXCEPTION 'location % of message % is still retained or on legal hold', OLD.id, OLD.message_sha256
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd

-- A message row can only be deleted with its own tombstone: the one with
-- its seq (unique per row), found through deleted_messages_sha_idx.
-- Every tombstone, also one written before this migration, carries the
-- seq of the row it records.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION messages_tombstone_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM deleted_messages d WHERE d.sha256 = OLD.sha256 AND d.message_seq = OLD.seq) THEN
        RAISE EXCEPTION 'message % has no deletion record', OLD.sha256 USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd

-- A message's size, hash and store never change; the counters rely on the
-- first two, and the files and the attestation on all three. The one
-- exception is the storage separation of part 3: a row moves from the
-- store of a customer group to the store of an account of that group.
-- +goose StatementBegin
CREATE FUNCTION messages_storage_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.size IS DISTINCT FROM NEW.size OR OLD.sha256 IS DISTINCT FROM NEW.sha256 THEN
        RAISE EXCEPTION 'messages.size and messages.sha256 never change (storage counters)'
            USING ERRCODE = 'check_violation';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM message_stores o
        JOIN message_stores n ON n.id = NEW.store_id
        JOIN accounts a ON a.id = n.account_id
        LEFT JOIN users u ON u.id = a.owner_id
        WHERE o.id = OLD.store_id AND o.group_id IS NOT NULL AND u.group_id = o.group_id)
    THEN
        RAISE EXCEPTION 'message % cannot move from store % to store %', OLD.sha256, OLD.store_id, NEW.store_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
DROP TRIGGER messages_storage_guard ON messages;
CREATE TRIGGER messages_storage_guard BEFORE UPDATE OF size, sha256, store_id ON messages
    FOR EACH ROW WHEN (OLD.size IS DISTINCT FROM NEW.size OR OLD.sha256 IS DISTINCT FROM NEW.sha256
                       OR OLD.store_id IS DISTINCT FROM NEW.store_id)
    EXECUTE FUNCTION messages_storage_guard();

-- +goose Down

-- Only an archive whose every row is in store 0 goes back to keys by hash
-- (goose then keeps everything).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM messages WHERE store_id <> 0)
       OR EXISTS (SELECT 1 FROM deletion_candidates WHERE store_id <> 0)
       OR EXISTS (SELECT 1 FROM blob_removals WHERE store_id <> 0)
       OR EXISTS (SELECT 1 FROM deleted_messages WHERE store_id <> 0)
       OR EXISTS (SELECT 1 FROM deletion_marks WHERE store_id <> 0) THEN
        RAISE EXCEPTION 'messages are stored outside the legacy store 0; restore the backup from before the upgrade instead';
    END IF;
END $$;
-- +goose StatementEnd
LOCK TABLE messages, message_locations, attachment_texts, attachment_index_state, jobs,
    deletion_candidates, blob_removals, deleted_messages, deletion_marks IN ACCESS EXCLUSIVE MODE;

DROP TRIGGER messages_storage_guard ON messages;
DROP FUNCTION messages_storage_guard();
CREATE TRIGGER messages_storage_guard BEFORE UPDATE OF size, sha256 ON messages
    FOR EACH ROW WHEN (OLD.size IS DISTINCT FROM NEW.size OR OLD.sha256 IS DISTINCT FROM NEW.sha256)
    EXECUTE FUNCTION storage_refuse_size_change();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION messages_tombstone_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM deleted_messages d WHERE d.sha256 = OLD.sha256 AND d.archived_at = OLD.created_at) THEN
        RAISE EXCEPTION 'message % has no deletion record', OLD.sha256 USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION message_locations_retention_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    m       messages%ROWTYPE;
    purging text := nullif(current_setting('mail_archive.purge_account', true), '');
    until   timestamptz;
BEGIN
    SELECT * INTO STRICT m FROM messages WHERE sha256 = OLD.message_sha256;
    IF location_held(OLD.message_sha256, OLD.folder_id, m.sent_at, OLD.internal_date) THEN
        RAISE EXCEPTION 'location % of message % is still retained or on legal hold', OLD.id, OLD.message_sha256
            USING ERRCODE = 'restrict_violation';
    END IF;
    until := location_retain_until(OLD.folder_id, m.sent_at, OLD.internal_date, m.created_at);
    IF until > now() AND NOT (
        purging IS NOT NULL
        AND until = 'infinity'
        AND EXISTS (SELECT 1 FROM folders f JOIN accounts a ON a.id = f.account_id
                    WHERE f.id = OLD.folder_id AND a.id::text = purging AND a.removed_at IS NOT NULL)
        AND EXISTS (SELECT 1 FROM account_purges p
                    WHERE p.account_id::text = purging AND p.state = 'confirmed'))
    THEN
        RAISE EXCEPTION 'location % of message % is still retained or on legal hold', OLD.id, OLD.message_sha256
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd

DROP FUNCTION message_job_key(bigint, bpchar);

DROP INDEX message_locations_attachment_pending_idx;
CREATE INDEX message_locations_attachment_pending_idx ON message_locations (message_sha256) WHERE NOT attachment_text_ok;
DROP INDEX messages_sha_size_idx;
CREATE INDEX messages_sha_size_idx ON messages (sha256) INCLUDE (size);

ALTER TABLE jobs DROP CONSTRAINT jobs_message_fkey;
ALTER TABLE attachment_index_state DROP CONSTRAINT attachment_index_state_message_fkey;
ALTER TABLE attachment_texts DROP CONSTRAINT attachment_texts_message_fkey;
ALTER TABLE message_locations DROP CONSTRAINT message_locations_message_fkey;

ALTER TABLE blob_removals DROP CONSTRAINT blob_removals_pkey;
ALTER TABLE blob_removals ADD PRIMARY KEY (sha256);
DROP INDEX deletion_candidates_pending_idx;
CREATE INDEX deletion_candidates_pending_idx ON deletion_candidates (run_id, message_sha256) WHERE state = 'pending';
ALTER TABLE deletion_candidates DROP CONSTRAINT deletion_candidates_pkey;
ALTER TABLE deletion_candidates ADD PRIMARY KEY (run_id, message_sha256);
ALTER TABLE attachment_index_state DROP CONSTRAINT attachment_index_state_pkey;
ALTER TABLE attachment_index_state ADD PRIMARY KEY (message_sha256);
ALTER TABLE attachment_texts DROP CONSTRAINT attachment_texts_pkey;
ALTER TABLE attachment_texts ADD PRIMARY KEY (message_sha256, part_index);

ALTER TABLE messages DROP CONSTRAINT messages_store_id_fkey;
ALTER TABLE messages DROP CONSTRAINT messages_pkey;
ALTER TABLE messages ADD PRIMARY KEY (sha256);

ALTER TABLE message_locations ADD CONSTRAINT message_locations_message_sha256_fkey
    FOREIGN KEY (message_sha256) REFERENCES messages (sha256) ON DELETE RESTRICT;
ALTER TABLE attachment_texts ADD CONSTRAINT attachment_texts_message_sha256_fkey
    FOREIGN KEY (message_sha256) REFERENCES messages (sha256) ON DELETE CASCADE;
ALTER TABLE attachment_index_state ADD CONSTRAINT attachment_index_state_message_sha256_fkey
    FOREIGN KEY (message_sha256) REFERENCES messages (sha256) ON DELETE CASCADE;
ALTER TABLE jobs ADD CONSTRAINT jobs_message_sha256_fkey
    FOREIGN KEY (message_sha256) REFERENCES messages (sha256) ON DELETE CASCADE;

ALTER TABLE deletion_marks DROP COLUMN store_id;
ALTER TABLE deleted_messages DROP COLUMN store_id;
ALTER TABLE blob_removals DROP COLUMN store_id;
ALTER TABLE deletion_candidates DROP COLUMN store_id;
ALTER TABLE jobs DROP COLUMN store_id;
ALTER TABLE attachment_index_state DROP COLUMN store_id;
ALTER TABLE attachment_texts DROP COLUMN store_id;
ALTER TABLE message_locations DROP COLUMN store_id;
ALTER TABLE messages DROP COLUMN store_id;

DROP TABLE message_stores;
