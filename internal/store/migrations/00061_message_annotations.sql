-- +goose Up

-- Users' own tags and notes on messages (pklnx/archivum#269, part 1): one
-- table, its entries in the change log of 00060, and the API-key scope
-- annotate. See docs/development/architecture.md, "Tags and notes".
--
-- Writers of users wait until the migration ends (the new foreign key), and
-- so does everything that reads or writes api_keys or the change log: syncs,
-- deliveries and deletions. No table is rewritten; the new CHECK and the
-- partial index each read the change log once.
-- docs/guide/operations.md, "One-time steps", gives the measured time.
LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE api_keys IN ACCESS EXCLUSIVE MODE;
LOCK TABLE offline_changes IN ACCESS EXCLUSIVE MODE;

-- One row per user and message with tags, a note or both; an entry that
-- loses the last of them is deleted. No foreign key to messages and no
-- trigger on the mail tables: an entry never holds up or fails a deletion.
-- The web server deletes entries whose message the user no longer sees
-- (store.SweepAnnotations).
CREATE TABLE message_annotations (
    user_id       BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    sha256        CHAR(64)    NOT NULL,
    -- A new random value on every change: it never comes back after a
    -- deletion or a restore, as a counter would.
    version       UUID        NOT NULL,
    -- The same for the note alone; NULL without a note.
    note_version  UUID,
    -- Bytes of the tags and the note in plaintext, for the limits.
    size          INTEGER     NOT NULL CHECK (size > 0),
    changed_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Form 0 is plaintext (tags, note), form 1 sealed: both in one record.
    crypt_version SMALLINT    NOT NULL DEFAULT 0,
    crypt_key_id  SMALLINT,
    tags          TEXT[],
    note          TEXT,
    sealed        BYTEA,
    PRIMARY KEY (user_id, sha256),
    -- Every term is true or false, never NULL: a CHECK lets NULL pass.
    CONSTRAINT message_annotations_form_check CHECK (
        CASE crypt_version
        WHEN 0 THEN crypt_key_id IS NULL AND sealed IS NULL AND tags IS NOT NULL
            AND note IS DISTINCT FROM '' AND (note IS NULL) = (note_version IS NULL)
            AND (cardinality(tags) > 0 OR note IS NOT NULL)
        WHEN 1 THEN crypt_key_id IS NOT NULL AND crypt_key_id > 0 AND sealed IS NOT NULL
            AND tags IS NULL AND note IS NULL
        ELSE false END)
);

-- Kind 4 of the change log: a user's entry on a message (new, changed or
-- gone). Like the others it is a hint, without a foreign key.
ALTER TABLE offline_changes ADD COLUMN user_id BIGINT;
ALTER TABLE offline_changes DROP CONSTRAINT offline_changes_kind_check;
ALTER TABLE offline_changes ADD CONSTRAINT offline_changes_kind_check CHECK (
    CASE kind
    WHEN 1 THEN account_id IS NOT NULL AND location_id IS NOT NULL AND store_id IS NULL AND sha256 IS NULL AND user_id IS NULL
    WHEN 2 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL AND user_id IS NULL
    WHEN 3 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL AND user_id IS NULL
    WHEN 4 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NULL AND sha256 IS NOT NULL AND user_id IS NOT NULL
    ELSE false END
);
CREATE INDEX offline_changes_user_idx ON offline_changes (user_id, xid, id) WHERE user_id IS NOT NULL;

-- A change of form (sealing) keeps the version and logs nothing. Neither
-- does the removal of the user, whose row is gone when the foreign key
-- deletes the entries: no device of theirs is left to read it.
-- +goose StatementBegin
CREATE FUNCTION offline_log_annotation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'DELETE' THEN
        INSERT INTO offline_changes (kind, user_id, sha256) VALUES (4, NEW.user_id, NEW.sha256);
    ELSIF EXISTS (SELECT 1 FROM users WHERE id = OLD.user_id) THEN
        INSERT INTO offline_changes (kind, user_id, sha256) VALUES (4, OLD.user_id, OLD.sha256);
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER message_annotations_offline_insert AFTER INSERT ON message_annotations
    FOR EACH ROW EXECUTE FUNCTION offline_log_annotation();
CREATE TRIGGER message_annotations_offline_delete AFTER DELETE ON message_annotations
    FOR EACH ROW EXECUTE FUNCTION offline_log_annotation();
CREATE TRIGGER message_annotations_offline_update AFTER UPDATE ON message_annotations
    FOR EACH ROW WHEN (OLD.version IS DISTINCT FROM NEW.version)
    EXECUTE FUNCTION offline_log_annotation();

-- The scope annotate for API keys; metrics stays alone in its key (00043).
-- The device tables of 00056 allow annotate already.
ALTER TABLE api_keys DROP CONSTRAINT api_keys_scopes_check;
ALTER TABLE api_keys ADD CONSTRAINT api_keys_scopes_check CHECK (
    cardinality(scopes) >= 1
    AND scopes <@ ARRAY['read', 'sync', 'annotate', 'metrics']::text[]
    AND (NOT 'metrics' = ANY (scopes) OR scopes = ARRAY['metrics']::text[])
);

-- +goose Down

-- For development only: every tag and note is lost, and an API key keeps
-- its other scopes or, with annotate alone, goes.
LOCK TABLE users IN ACCESS EXCLUSIVE MODE;
LOCK TABLE api_keys IN ACCESS EXCLUSIVE MODE;
LOCK TABLE offline_changes IN ACCESS EXCLUSIVE MODE;
DROP TABLE message_annotations;
DROP FUNCTION offline_log_annotation();
DELETE FROM offline_changes WHERE kind = 4;
ALTER TABLE offline_changes DROP CONSTRAINT offline_changes_kind_check;
DROP INDEX offline_changes_user_idx;
ALTER TABLE offline_changes DROP COLUMN user_id;
ALTER TABLE offline_changes ADD CONSTRAINT offline_changes_kind_check CHECK (
    CASE kind
    WHEN 1 THEN account_id IS NOT NULL AND location_id IS NOT NULL AND store_id IS NULL AND sha256 IS NULL
    WHEN 2 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL
    WHEN 3 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL
    ELSE false END
);
DELETE FROM api_keys WHERE scopes = ARRAY['annotate']::text[];
UPDATE api_keys SET scopes = array_remove(scopes, 'annotate') WHERE 'annotate' = ANY (scopes);
ALTER TABLE api_keys DROP CONSTRAINT api_keys_scopes_check;
ALTER TABLE api_keys ADD CONSTRAINT api_keys_scopes_check CHECK (
    cardinality(scopes) >= 1
    AND scopes <@ ARRAY['read', 'sync', 'metrics']::text[]
    AND (NOT 'metrics' = ANY (scopes) OR scopes = ARRAY['metrics']::text[])
);
