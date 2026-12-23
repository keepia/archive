-- +goose Up

-- The change log behind offline copies on devices (pklnx/archivum#245,
-- part 1): triggers record which locations and texts changed, a device
-- reads the changes since its cursor. See docs/development/architecture.md,
-- "Offline copies: the change log".
--
-- Writers and readers of the tables below wait until the migration ends
-- (ACCESS EXCLUSIVE). It rewrites, scans and indexes none of them: every
-- new column is nullable or has a constant default, and there is no
-- backfill. messages comes first, as in 00047, 00048 and 00053. A running
-- deletion takes the tables in another order, so
-- docs/guide/operations.md, "One-time steps", says to stop web and worker
-- first.
LOCK TABLE messages, message_locations, attachment_texts, attachment_index_state, envelopes,
    customer_groups, devices, device_authorizations IN ACCESS EXCLUSIVE MODE;

-- One row per change, written by the triggers below in the transaction of
-- the change. An entry is a hint: a reader takes the state from the tables,
-- so an entry too many does no harm. kind 1: a location of an account
-- (new, changed or gone); 2: the index data of a stored copy (body text,
-- recipients, thread); 3: its attachment texts. No foreign keys: a removal
-- outlives its row, and the log locks no user and no account. Rows go
-- after 70 days (store.PruneOfflineChanges).
CREATE TABLE offline_changes (
    id          BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- The top-level transaction. Readers stop before the oldest one still
    -- open, so a late commit is delayed, never skipped.
    xid         xid8        NOT NULL DEFAULT pg_current_xact_id(),
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind        SMALLINT    NOT NULL,
    account_id  BIGINT,
    location_id BIGINT,
    store_id    BIGINT,
    sha256      CHAR(64),
    -- An account a trigger cannot resolve fails the statement here: a
    -- silent gap would be worse.
    CONSTRAINT offline_changes_kind_check CHECK (
        CASE kind
        WHEN 1 THEN account_id IS NOT NULL AND location_id IS NOT NULL AND store_id IS NULL AND sha256 IS NULL
        WHEN 2 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL
        WHEN 3 THEN account_id IS NULL AND location_id IS NULL AND store_id IS NOT NULL AND sha256 IS NOT NULL
        ELSE false END)
);
CREATE INDEX offline_changes_account_idx ON offline_changes (account_id, xid, id) WHERE account_id IS NOT NULL;
CREATE INDEX offline_changes_store_idx ON offline_changes (store_id, xid, id) WHERE store_id IS NOT NULL;
CREATE INDEX offline_changes_at_idx ON offline_changes (at);

-- The database this is: the cluster's system identifier and the
-- database's OID. A dump loaded into another cluster, or into a database
-- created again in the same one, gives another value.
-- +goose StatementBegin
CREATE FUNCTION offline_feed_identity() RETURNS text LANGUAGE sql STABLE AS $$
    SELECT (SELECT system_identifier FROM pg_control_system())::text || '/'
        || (SELECT oid FROM pg_database WHERE datname = current_database())::text
$$;
-- +goose StatementEnd

-- One row. epoch: every cursor names it, and a new one refuses them all;
-- it is random and set when the database was, or may have been, set back
-- (a restore). horizon: the highest transaction with a pruned entry; a
-- cursor at or below it may have missed entries. A new epoch and the
-- pruning lock this row first and then change the log; the triggers never
-- touch it.
CREATE TABLE offline_feed (
    id       BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
    epoch    UUID    NOT NULL DEFAULT gen_random_uuid(),
    horizon  xid8    NOT NULL DEFAULT '0',
    identity TEXT    NOT NULL
);
INSERT INTO offline_feed (identity) VALUES (offline_feed_identity());

-- "No offline copies" of the group's encrypted accounts (part 2 sets it).
ALTER TABLE customer_groups ADD COLUMN no_offline_copies BOOLEAN NOT NULL DEFAULT false;

-- Counts the changes of an envelope's content or sealed form.
ALTER TABLE envelopes ADD COLUMN revision INTEGER NOT NULL DEFAULT 0;

-- The sign-in was confirmed with the text that names the offline copy
-- (part 3 sets it).
ALTER TABLE device_authorizations ADD COLUMN offline_copy BOOLEAN NOT NULL DEFAULT false;
-- feed_xid is the highest position handed out to the device, within
-- feed_epoch; feed_at its last successful check.
ALTER TABLE devices
    ADD COLUMN offline_copy BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN feed_xid     xid8,
    ADD COLUMN feed_epoch   UUID,
    ADD COLUMN feed_at      TIMESTAMPTZ,
    ADD CONSTRAINT devices_feed_check CHECK ((feed_xid IS NULL) = (feed_epoch IS NULL)) NOT VALID;

-- message_locations. New and deleted rows are logged per statement from a
-- transition table (as 00041), changed ones per row with WHEN: a
-- transition table would copy every row a statement touches, also those of
-- a whole folder whose last_seen_at alone changes. The WHEN lists every
-- column a device gets; it names no UPDATE OF columns, so that a value a
-- BEFORE trigger sets counts too.
-- +goose StatementBegin
CREATE FUNCTION offline_log_locations() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO offline_changes (kind, account_id, location_id)
    SELECT 1, f.account_id, r.id FROM offline_rows r LEFT JOIN folders f ON f.id = r.folder_id;
    RETURN NULL;
END $$;
-- +goose StatementEnd
-- A location that moves to a folder of another account is logged for both.
-- +goose StatementBegin
CREATE FUNCTION offline_log_location_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    acc  bigint;
    prev bigint;
BEGIN
    SELECT account_id INTO acc FROM folders WHERE id = NEW.folder_id;
    INSERT INTO offline_changes (kind, account_id, location_id) VALUES (1, acc, NEW.id);
    IF NEW.folder_id IS DISTINCT FROM OLD.folder_id THEN
        SELECT account_id INTO prev FROM folders WHERE id = OLD.folder_id;
        IF prev IS DISTINCT FROM acc THEN
            INSERT INTO offline_changes (kind, account_id, location_id) VALUES (1, prev, OLD.id);
        END IF;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER message_locations_offline_insert AFTER INSERT ON message_locations
    REFERENCING NEW TABLE AS offline_rows FOR EACH STATEMENT EXECUTE FUNCTION offline_log_locations();
CREATE TRIGGER message_locations_offline_delete AFTER DELETE ON message_locations
    REFERENCING OLD TABLE AS offline_rows FOR EACH STATEMENT EXECUTE FUNCTION offline_log_locations();
CREATE TRIGGER message_locations_offline_update AFTER UPDATE ON message_locations
    FOR EACH ROW WHEN (OLD.flags IS DISTINCT FROM NEW.flags
        OR OLD.gone_at IS DISTINCT FROM NEW.gone_at
        OR OLD.folder_id IS DISTINCT FROM NEW.folder_id
        OR OLD.store_id IS DISTINCT FROM NEW.store_id
        OR OLD.message_sha256 IS DISTINCT FROM NEW.message_sha256
        OR OLD.uidvalidity IS DISTINCT FROM NEW.uidvalidity
        OR OLD.uid IS DISTINCT FROM NEW.uid
        OR OLD.internal_date IS DISTINCT FROM NEW.internal_date
        OR OLD.attachment_text_ok IS DISTINCT FROM NEW.attachment_text_ok)
    EXECUTE FUNCTION offline_log_location_change();

-- Texts are logged per stored copy and joined to locations when read:
-- spreading an entry over the locations here could miss one that another
-- transaction is inserting. That one logs its own location.
-- +goose StatementBegin
CREATE FUNCTION offline_log_index_data() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO offline_changes (kind, store_id, sha256) VALUES (2, NEW.store_id, NEW.sha256);
    RETURN NULL;
END $$;
-- +goose StatementEnd
-- index_version stands for every column store.SetIndexData writes. A
-- conversion to or from the sealed form changes no version and logs
-- nothing: the text stays the same.
CREATE TRIGGER messages_offline_update AFTER UPDATE ON messages
    FOR EACH ROW WHEN (OLD.index_version IS DISTINCT FROM NEW.index_version)
    EXECUTE FUNCTION offline_log_index_data();

-- +goose StatementBegin
CREATE FUNCTION offline_log_attachment_texts() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO offline_changes (kind, store_id, sha256)
    SELECT DISTINCT 3, r.store_id, r.message_sha256 FROM offline_rows r;
    RETURN NULL;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION offline_log_attachment_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO offline_changes (kind, store_id, sha256) VALUES (3, NEW.store_id, NEW.message_sha256);
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER attachment_texts_offline_insert AFTER INSERT ON attachment_texts
    REFERENCING NEW TABLE AS offline_rows FOR EACH STATEMENT EXECUTE FUNCTION offline_log_attachment_texts();
CREATE TRIGGER attachment_texts_offline_delete AFTER DELETE ON attachment_texts
    REFERENCING OLD TABLE AS offline_rows FOR EACH STATEMENT EXECUTE FUNCTION offline_log_attachment_texts();
CREATE TRIGGER attachment_texts_offline_update AFTER UPDATE ON attachment_texts
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status
        OR OLD.ocr_version IS DISTINCT FROM NEW.ocr_version
        OR OLD.part_index IS DISTINCT FROM NEW.part_index)
    EXECUTE FUNCTION offline_log_attachment_change();
-- The state counts only for a copy with attachment texts, and is inserted
-- in the transaction that inserts them: an INSERT needs no entry.
CREATE TRIGGER attachment_index_state_offline_update AFTER UPDATE ON attachment_index_state
    FOR EACH ROW WHEN (OLD.version IS DISTINCT FROM NEW.version)
    EXECUTE FUNCTION offline_log_attachment_change();

-- envelopes. The revision covers what a device gets and the sealed form,
-- not the derived columns (rcpt_text, rcpt_tokens, addr_keys). An envelope
-- is inserted in the transaction that inserts its location, and goes with
-- it: only an UPDATE is logged.
-- +goose StatementBegin
CREATE FUNCTION offline_envelope_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.revision := OLD.revision + 1;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER envelopes_offline_revision BEFORE UPDATE ON envelopes
    FOR EACH ROW WHEN (OLD.mail_from IS DISTINCT FROM NEW.mail_from
        OR OLD.rcpt_to IS DISTINCT FROM NEW.rcpt_to
        OR OLD.received_at IS DISTINCT FROM NEW.received_at
        OR OLD.client_ip IS DISTINCT FROM NEW.client_ip
        OR OLD.helo IS DISTINCT FROM NEW.helo
        OR OLD.crypt_version IS DISTINCT FROM NEW.crypt_version
        OR OLD.crypt_key_id IS DISTINCT FROM NEW.crypt_key_id
        OR OLD.sealed IS DISTINCT FROM NEW.sealed)
    EXECUTE FUNCTION offline_envelope_revision();
-- +goose StatementBegin
CREATE FUNCTION offline_log_envelope() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO offline_changes (kind, account_id, location_id)
    VALUES (1, (SELECT f.account_id FROM message_locations l JOIN folders f ON f.id = l.folder_id
                WHERE l.id = NEW.location_id), NEW.location_id);
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER envelopes_offline_update AFTER UPDATE ON envelopes
    FOR EACH ROW WHEN (OLD.revision IS DISTINCT FROM NEW.revision)
    EXECUTE FUNCTION offline_log_envelope();

-- +goose Down

-- The log, the group setting and the devices' positions go: every device
-- syncs its offline copy again after the next Up.
LOCK TABLE messages, message_locations, attachment_texts, attachment_index_state, envelopes,
    customer_groups, devices, device_authorizations IN ACCESS EXCLUSIVE MODE;
DROP TRIGGER envelopes_offline_update ON envelopes;
DROP TRIGGER envelopes_offline_revision ON envelopes;
DROP TRIGGER attachment_index_state_offline_update ON attachment_index_state;
DROP TRIGGER attachment_texts_offline_update ON attachment_texts;
DROP TRIGGER attachment_texts_offline_delete ON attachment_texts;
DROP TRIGGER attachment_texts_offline_insert ON attachment_texts;
DROP TRIGGER messages_offline_update ON messages;
DROP TRIGGER message_locations_offline_update ON message_locations;
DROP TRIGGER message_locations_offline_delete ON message_locations;
DROP TRIGGER message_locations_offline_insert ON message_locations;
DROP FUNCTION offline_log_envelope();
DROP FUNCTION offline_envelope_revision();
DROP FUNCTION offline_log_attachment_change();
DROP FUNCTION offline_log_attachment_texts();
DROP FUNCTION offline_log_index_data();
DROP FUNCTION offline_log_location_change();
DROP FUNCTION offline_log_locations();
ALTER TABLE devices
    DROP CONSTRAINT devices_feed_check,
    DROP COLUMN feed_at,
    DROP COLUMN feed_epoch,
    DROP COLUMN feed_xid,
    DROP COLUMN offline_copy;
ALTER TABLE device_authorizations DROP COLUMN offline_copy;
ALTER TABLE envelopes DROP COLUMN revision;
ALTER TABLE customer_groups DROP COLUMN no_offline_copies;
DROP TABLE offline_feed;
DROP FUNCTION offline_feed_identity();
DROP TABLE offline_changes;
