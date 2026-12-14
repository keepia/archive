-- +goose Up

-- Content encryption per account, the switch (keepia/archive#22, part 3a;
-- keepia/archive#109): the runs of the job content_crypt, the move of
-- legacy rows into the store of an account being switched on, and the
-- rule that an attachment text has the form of its message row. See
-- docs/development/architecture.md, "Content encryption".
--
-- A new table, two functions replaced or added and two constraint
-- triggers; no table is rewritten or scanned.

-- One row per switch of an account's content encryption: its direction,
-- the rows the job content_crypt has to convert and has converted, the
-- legacy rows it moved, and while it waits, why and for how many rows
-- ('separation': the account's separation from its group's store has not
-- ended; 'split': rows of retired stores that other stores hold too wait
-- for the storage split; 'file': a legacy row's file is missing or
-- damaged, verify names it; 'deferred': a deletion run or a message job
-- holds rows). A switch ends the open run of its account (superseded);
-- the job ends it when the account's rows are all in their new form
-- (done). ./ka status shows the open runs. Only the counters, the waiting
-- reason and the end change.
CREATE TABLE content_crypt_runs (
    id           BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id   BIGINT      NOT NULL,
    direction    TEXT        NOT NULL CHECK (direction IN ('on', 'off')),
    started_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    rows_total   BIGINT      NOT NULL DEFAULT 0 CHECK (rows_total >= 0),
    rows_done    BIGINT      NOT NULL DEFAULT 0 CHECK (rows_done >= 0),
    moves        BIGINT      NOT NULL DEFAULT 0 CHECK (moves >= 0),
    waiting      TEXT        CHECK (waiting IN ('separation', 'split', 'file', 'deferred')),
    waiting_rows BIGINT      NOT NULL DEFAULT 0 CHECK (waiting_rows >= 0),
    finished_at  TIMESTAMPTZ,
    outcome      TEXT        CHECK (outcome IN ('done', 'superseded')),
    CHECK ((finished_at IS NULL) = (outcome IS NULL)),
    CHECK (finished_at IS NULL OR waiting IS NULL)
);
CREATE UNIQUE INDEX content_crypt_runs_open_idx ON content_crypt_runs (account_id) WHERE finished_at IS NULL;
CREATE INDEX content_crypt_runs_account_idx ON content_crypt_runs (account_id, id);

-- +goose StatementBegin
CREATE FUNCTION content_crypt_runs_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR NEW.id IS DISTINCT FROM OLD.id OR NEW.account_id IS DISTINCT FROM OLD.account_id
       OR NEW.direction IS DISTINCT FROM OLD.direction OR NEW.started_at IS DISTINCT FROM OLD.started_at
       OR (OLD.finished_at IS NOT NULL AND (NEW.finished_at IS DISTINCT FROM OLD.finished_at
                                            OR NEW.outcome IS DISTINCT FROM OLD.outcome)) THEN
        RAISE EXCEPTION 'content_crypt_runs is append-only; only its counters and waiting reason change, and its end is set once'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER content_crypt_runs_append_only BEFORE UPDATE OR DELETE ON content_crypt_runs
    FOR EACH ROW EXECUTE FUNCTION content_crypt_runs_guard();

-- messages_storage_guard of 00047 with a second exception: the move of a
-- legacy row by the job content_crypt (store.SettleRow, SettleMode
-- Encrypt). A row may move from a retired store (store 0, or a group
-- store retired by a "not allowed" choice) to the account store of an
-- account whose content encryption is enabling, when no other store holds
-- the row: every location on it belongs to an account of that store, and
-- no other store has a holding of it. The account is locked FOR KEY SHARE,
-- as the content triggers lock it (content_store_on): a switch off (FOR
-- UPDATE) either commits before and is seen here, or waits for the move.
-- The row's locations are still on the old store when this runs (the
-- foreign keys cascade after the update). Size and hash never change.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION messages_storage_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    acc   bigint;
    state text;
BEGIN
    IF OLD.size IS DISTINCT FROM NEW.size OR OLD.sha256 IS DISTINCT FROM NEW.sha256 THEN
        RAISE EXCEPTION 'messages.size and messages.sha256 never change (storage counters)'
            USING ERRCODE = 'check_violation';
    END IF;
    IF EXISTS (
        SELECT 1 FROM message_stores o
        JOIN message_stores n ON n.id = NEW.store_id
        JOIN accounts a ON a.id = n.account_id
        LEFT JOIN users u ON u.id = a.owner_id
        WHERE o.id = OLD.store_id AND o.group_id IS NOT NULL AND u.group_id = o.group_id)
    THEN
        RETURN NEW;
    END IF;
    SELECT n.account_id INTO acc
    FROM message_stores o JOIN message_stores n ON n.id = NEW.store_id
    WHERE o.id = OLD.store_id AND o.retired_at IS NOT NULL AND n.account_id IS NOT NULL;
    IF acc IS NOT NULL THEN
        SELECT content_encryption INTO state FROM accounts WHERE id = acc FOR KEY SHARE;
        IF state = 'enabling'
           AND NOT EXISTS (SELECT 1 FROM store_holdings h
                           WHERE h.row_store_id = OLD.store_id AND h.sha256 = OLD.sha256 AND h.store_id <> NEW.store_id)
           AND NOT EXISTS (SELECT 1 FROM message_locations l
                           JOIN folders f ON f.id = l.folder_id
                           JOIN accounts x ON x.id = f.account_id
                           WHERE l.store_id = OLD.store_id AND l.message_sha256 = OLD.sha256 AND x.store_id <> NEW.store_id)
        THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'message % cannot move from store % to store %', OLD.sha256, OLD.store_id, NEW.store_id
        USING ERRCODE = 'check_violation';
END
$$;
-- +goose StatementEnd

-- An attachment text always has the form of its message row (the form
-- rule of #22): sealed texts only on a sealed row, plaintext texts only on
-- a plaintext row. The writers read the row's form under its lock, and the
-- job converts a row with its texts in one transaction; these deferred
-- checks make any other state fail at commit, so a legal hold's plaintext
-- pass and its sealed pass, which each look at one form of row with the
-- texts of that form, can never both miss a message. The check runs on the
-- current rows at commit: one probe of attachment_texts' primary key per
-- changed message row, one of messages' per changed text.
-- +goose StatementBegin
CREATE FUNCTION content_texts_form_check(s bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM messages m
               JOIN attachment_texts t ON t.store_id = m.store_id AND t.message_sha256 = m.sha256
               WHERE m.store_id = s AND m.sha256 = sha AND (t.crypt_version > 0) <> (m.crypt_version > 0)) THEN
        RAISE EXCEPTION 'an attachment text of message % in store % is not in the form of its row', sha, s
            USING ERRCODE = 'check_violation';
    END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION attachment_texts_form_match() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM content_texts_form_check(NEW.store_id, NEW.message_sha256);
    RETURN NULL;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION messages_texts_form_match() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM content_texts_form_check(NEW.store_id, NEW.sha256);
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER attachment_texts_form_match AFTER INSERT OR UPDATE OF crypt_version, store_id ON attachment_texts
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION attachment_texts_form_match();
CREATE CONSTRAINT TRIGGER messages_texts_form_match AFTER UPDATE OF crypt_version ON messages
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.crypt_version IS DISTINCT FROM NEW.crypt_version)
    EXECUTE FUNCTION messages_texts_form_match();

-- +goose Down
-- A run that has not ended would lose its record and leave its account
-- half converted; refuse while one is open (goose then keeps everything).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM content_crypt_runs WHERE finished_at IS NULL) THEN
        RAISE EXCEPTION 'a content encryption run has not ended; let the worker finish it before rolling back';
    END IF;
END $$;
-- +goose StatementEnd

DROP TRIGGER messages_texts_form_match ON messages;
DROP TRIGGER attachment_texts_form_match ON attachment_texts;
DROP FUNCTION messages_texts_form_match();
DROP FUNCTION attachment_texts_form_match();
DROP FUNCTION content_texts_form_check(bigint, bpchar);

-- messages_storage_guard as 00047 created it.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION messages_storage_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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

DELETE FROM jobs WHERE kind = 'content_crypt';
DROP TABLE content_crypt_runs;
DROP FUNCTION content_crypt_runs_guard();
