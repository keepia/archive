-- +goose Up

-- The deletion records of a save by account and customer group
-- (pklnx/archivum#266): a save asks for the messages deleted from its
-- account or its group, and reads only the records of these two and those
-- that count for every group. See docs/development/architecture.md,
-- "Deleted messages per customer group".
--
-- deletion_marks and deleted_messages stay the record and do not change;
-- every row here follows from them. Triggers write it, not the
-- application, so that the deletions of a process of an older version are
-- in it too.
CREATE TABLE deletion_mark_keys (
    -- 0: a tombstone without a mark, which counts for every group;
    -- 1: scope_id is an account; 2: scope_id is a customer group, 0 for
    -- the accounts without an owner.
    scope       SMALLINT    NOT NULL CHECK (scope IN (0, 1, 2)),
    scope_id    BIGINT      NOT NULL,
    sha256      CHAR(64)    NOT NULL,
    -- The earliest of its records.
    archived_at TIMESTAMPTZ NOT NULL,
    CHECK (scope <> 0 OR scope_id = 0)
);

-- Deletion runs and purges wait until the migration ends; saves and reads
-- go on. A deletion writes the two tables in this order too.
LOCK TABLE deleted_messages, deletion_marks IN SHARE ROW EXCLUSIVE MODE;

INSERT INTO deletion_mark_keys (scope, scope_id, sha256, archived_at)
SELECT 0, 0, d.sha256, min(d.archived_at)
FROM deleted_messages d
WHERE NOT EXISTS (SELECT 1 FROM deletion_marks k WHERE k.tombstone_id = d.id)
GROUP BY d.sha256
UNION ALL
SELECT x.scope, x.id, k.sha256, min(k.archived_at)
FROM deletion_marks k
CROSS JOIN LATERAL (
    SELECT 1::smallint AS scope, unnest(k.account_ids) AS id
    UNION ALL
    SELECT 2::smallint, unnest(k.group_ids)) x
GROUP BY x.scope, x.id, k.sha256;
-- Its only index: a lookup has no other way to read the table.
ALTER TABLE deletion_mark_keys ADD PRIMARY KEY (scope, scope_id, sha256);

-- A mark counts for each account and group it names.
-- +goose StatementBegin
CREATE FUNCTION deletion_marks_keys() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO deletion_mark_keys AS e (scope, scope_id, sha256, archived_at)
    SELECT x.scope, x.id, k.sha256, min(k.archived_at)
    FROM new_marks k
    CROSS JOIN LATERAL (
        SELECT 1::smallint AS scope, unnest(k.account_ids) AS id
        UNION ALL
        SELECT 2::smallint, unnest(k.group_ids)) x
    GROUP BY x.scope, x.id, k.sha256
    ORDER BY 1, 2, 3
    ON CONFLICT (scope, scope_id, sha256) DO UPDATE SET archived_at = EXCLUDED.archived_at
        WHERE EXCLUDED.archived_at < e.archived_at;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER deletion_marks_keys AFTER INSERT ON deletion_marks
    REFERENCING NEW TABLE AS new_marks FOR EACH STATEMENT EXECUTE FUNCTION deletion_marks_keys();

-- A tombstone that no mark references counts for every group: written by a
-- process of a version before 1.6.0. A deletion writes the tombstone before
-- its mark, so only the commit can tell.
-- +goose StatementBegin
CREATE FUNCTION deleted_messages_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM deletion_marks k WHERE k.tombstone_id = NEW.id) THEN
        INSERT INTO deletion_mark_keys AS e (scope, scope_id, sha256, archived_at)
        VALUES (0, 0, NEW.sha256, NEW.archived_at)
        ON CONFLICT (scope, scope_id, sha256) DO UPDATE SET archived_at = EXCLUDED.archived_at
            WHERE EXCLUDED.archived_at < e.archived_at;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER deleted_messages_key AFTER INSERT ON deleted_messages
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION deleted_messages_key();

-- Rows are only added or get an earlier date.
CREATE TRIGGER deletion_mark_keys_no_delete BEFORE DELETE ON deletion_mark_keys
    FOR EACH ROW EXECUTE FUNCTION refuse_change();
CREATE TRIGGER deletion_mark_keys_no_truncate BEFORE TRUNCATE ON deletion_mark_keys
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();

-- The holding of a location is found by its key, the store and the hash.
-- The row's store is checked as before, but as an expression, so that
-- store_holdings_row_idx cannot be used to find it: a location then reads
-- one holding, however many stores hold the same row.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION location_hold(s bigint, r bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM messages WHERE store_id = r AND sha256 = sha FOR SHARE;
    UPDATE store_holdings SET locations = locations + 1
    WHERE store_id = s AND sha256 = sha AND row_store_id + 0 = r;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'row (%, %) is not held by store %', r, sha, s USING ERRCODE = 'KA001';
    END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION location_release(s bigint, r bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM store_holdings WHERE store_id = s AND sha256 = sha AND row_store_id + 0 = r AND locations = 1;
    IF NOT FOUND THEN
        UPDATE store_holdings SET locations = locations - 1
        WHERE store_id = s AND sha256 = sha AND row_store_id + 0 = r;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down

-- Nothing is lost: the next Up fills the table again from the records. The
-- two functions are those of 00048.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION location_hold(s bigint, r bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM messages WHERE store_id = r AND sha256 = sha FOR SHARE;
    UPDATE store_holdings SET locations = locations + 1
    WHERE store_id = s AND sha256 = sha AND row_store_id = r;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'row (%, %) is not held by store %', r, sha, s USING ERRCODE = 'KA001';
    END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION location_release(s bigint, r bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM store_holdings WHERE store_id = s AND sha256 = sha AND row_store_id = r AND locations = 1;
    IF NOT FOUND THEN
        UPDATE store_holdings SET locations = locations - 1
        WHERE store_id = s AND sha256 = sha AND row_store_id = r;
    END IF;
END $$;
-- +goose StatementEnd
LOCK TABLE deleted_messages, deletion_marks IN ACCESS EXCLUSIVE MODE;
DROP TRIGGER deleted_messages_key ON deleted_messages;
DROP FUNCTION deleted_messages_key();
DROP TRIGGER deletion_marks_keys ON deletion_marks;
DROP FUNCTION deletion_marks_keys();
DROP TABLE deletion_mark_keys;
