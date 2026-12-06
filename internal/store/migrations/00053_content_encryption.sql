-- +goose Up

-- Content encryption per account (keepia/archive#22, part 1a): the schema
-- for sealed message rows, attachment texts and envelopes, the instance
-- content keys, and the triggers that keep sealed and plaintext content
-- where they belong. No account is switched on by this version (part 3
-- builds the switch), so every row stays plaintext. See
-- docs/development/architecture.md, "Content encryption".
--
-- Writers and readers of the tables below wait until the migration ends
-- (ACCESS EXCLUSIVE): the new columns have constant defaults (no table
-- rewrite), but the form checks are validated by one scan each, the
-- partial indexes are built by one scan each (they cover no row yet), and
-- the thread index is rebuilt with a sort of every message.
-- docs/guide/operations.md, "One-time steps", gives the measured time and
-- says to stop web and worker first. messages comes first, as in 00048.
LOCK TABLE messages, message_locations, attachment_texts, envelopes, accounts, message_stores
    IN ACCESS EXCLUSIVE MODE;

-- The content keys of the instance: 32 random bytes each, wrapped under a
-- data key of encryption at rest (data_key_id, the keyring's 32-bit id).
-- The current key is the newest that is not retired. A key is retired, and
-- its wrapped form cleared, once no sealed value names it (part 3), or by
-- `encryption disable`. Rows are never deleted: a sealed value names its
-- key by id.
CREATE TABLE content_keys (
    id          SMALLINT    PRIMARY KEY CHECK (id > 0),
    data_key_id BIGINT      CHECK (data_key_id > 0 AND data_key_id < 4294967296),
    wrapped     BYTEA       CHECK (octet_length(wrapped) = 60),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    retired_at  TIMESTAMPTZ,
    CHECK ((retired_at IS NULL) = (wrapped IS NOT NULL)),
    CHECK ((wrapped IS NULL) = (data_key_id IS NULL))
);
-- +goose StatementBegin
CREATE FUNCTION content_keys_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' OR NEW.id IS DISTINCT FROM OLD.id OR NEW.created_at IS DISTINCT FROM OLD.created_at
       OR (OLD.retired_at IS NOT NULL AND (NEW.retired_at IS DISTINCT FROM OLD.retired_at
                                           OR NEW.wrapped IS NOT NULL)) THEN
        RAISE EXCEPTION 'content keys are never deleted; only their wrapping changes, and a retired key stays retired'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER content_keys_guard BEFORE UPDATE OR DELETE ON content_keys
    FOR EACH ROW EXECUTE FUNCTION content_keys_guard();
CREATE TRIGGER content_keys_no_truncate BEFORE TRUNCATE ON content_keys
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_change();

-- The state of an account's content encryption: off, on, or a switch in
-- progress (part 3). The default is a constant: no table rewrite.
ALTER TABLE accounts ADD COLUMN content_encryption TEXT NOT NULL DEFAULT 'off'
    CONSTRAINT accounts_content_encryption_check
    CHECK (content_encryption IN ('off', 'enabling', 'on', 'disabling'));

-- The sealed form of a message row (crypt_version 1): every plaintext
-- content column empty; subject, addresses, attachment names, Message-ID,
-- In-Reply-To, References, thread ID and a preview sealed in sealed_meta,
-- the body text in sealed_body (NULL when the row has none); the keyed
-- search tokens and the keyed tags of Message-ID, In-Reply-To, References
-- and the thread ID. crypt_version 0 is plaintext with every new column
-- NULL. The generated search column is then empty for a sealed row, and
-- the trigram indexes hold nothing of it.
ALTER TABLE messages
    ADD COLUMN crypt_version   SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN crypt_key_id    SMALLINT,
    ADD COLUMN sealed_meta     BYTEA,
    ADD COLUMN sealed_body     BYTEA,
    ADD COLUMN tokens          tsvector,
    ADD COLUMN id_tag          TEXT,
    ADD COLUMN in_reply_to_tag TEXT,
    ADD COLUMN reference_tags  TEXT[],
    ADD COLUMN thread_tag      TEXT;
ALTER TABLE messages ADD CONSTRAINT messages_crypt_form_check CHECK (
    CASE crypt_version
    WHEN 0 THEN crypt_key_id IS NULL AND sealed_meta IS NULL AND sealed_body IS NULL AND tokens IS NULL
        AND id_tag IS NULL AND in_reply_to_tag IS NULL AND reference_tags IS NULL AND thread_tag IS NULL
    WHEN 1 THEN crypt_key_id > 0 AND sealed_meta IS NOT NULL AND tokens IS NOT NULL AND reference_tags IS NOT NULL
        AND message_id IS NULL AND subject IS NULL AND from_addr IS NULL AND body_text IS NULL
        AND to_addr IS NULL AND cc_addr IS NULL AND attachment_names IS NULL
        AND in_reply_to IS NULL AND reference_ids = '{}' AND thread_id IS NULL
    ELSE false END) NOT VALID;
ALTER TABLE messages VALIDATE CONSTRAINT messages_crypt_form_check;

-- An attachment text's file name and text are sealed together in sealed;
-- status and part_index stay plaintext. A sealed text has no body_text
-- whatever its status, so the plaintext rule of 00033 becomes the rule of
-- the plaintext form.
ALTER TABLE attachment_texts
    ADD COLUMN crypt_version SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN crypt_key_id  SMALLINT,
    ADD COLUMN sealed        BYTEA,
    ADD COLUMN tokens        tsvector;
ALTER TABLE attachment_texts DROP CONSTRAINT attachment_texts_check;
ALTER TABLE attachment_texts ADD CONSTRAINT attachment_texts_crypt_form_check CHECK (
    CASE crypt_version
    WHEN 0 THEN crypt_key_id IS NULL AND sealed IS NULL AND tokens IS NULL
        AND (body_text IS NULL) = (status NOT IN ('ok', 'truncated'))
    WHEN 1 THEN crypt_key_id > 0 AND sealed IS NOT NULL AND tokens IS NOT NULL
        AND body_text IS NULL AND filename = ''
    ELSE false END) NOT VALID;
ALTER TABLE attachment_texts VALIDATE CONSTRAINT attachment_texts_crypt_form_check;

-- An envelope's MAIL FROM, RCPT TO and HELO are sealed together in sealed,
-- with the keyed tokens of the recipients; client_ip and received_at stay
-- plaintext. The plaintext columns become NULL (helo '') on a sealed
-- envelope.
ALTER TABLE envelopes
    ADD COLUMN crypt_version SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN crypt_key_id  SMALLINT,
    ADD COLUMN sealed        BYTEA,
    ADD COLUMN rcpt_tokens   tsvector;
ALTER TABLE envelopes ALTER COLUMN mail_from DROP NOT NULL,
    ALTER COLUMN rcpt_to DROP NOT NULL,
    ALTER COLUMN rcpt_text DROP NOT NULL;
ALTER TABLE envelopes ADD CONSTRAINT envelopes_crypt_form_check CHECK (
    CASE crypt_version
    WHEN 0 THEN crypt_key_id IS NULL AND sealed IS NULL AND rcpt_tokens IS NULL
        AND mail_from IS NOT NULL AND rcpt_to IS NOT NULL AND rcpt_text IS NOT NULL
    WHEN 1 THEN crypt_key_id > 0 AND sealed IS NOT NULL AND rcpt_tokens IS NOT NULL
        AND mail_from IS NULL AND rcpt_to IS NULL AND rcpt_text IS NULL AND helo = ''
    ELSE false END) NOT VALID;
ALTER TABLE envelopes VALIDATE CONSTRAINT envelopes_crypt_form_check;

-- Indexes of the sealed rows only: empty until an account is switched on.
CREATE INDEX messages_tokens_idx ON messages USING gin (tokens) WHERE crypt_version > 0;
CREATE INDEX messages_id_tag_idx ON messages (id_tag) WHERE crypt_version > 0;
CREATE INDEX messages_in_reply_to_tag_idx ON messages (in_reply_to_tag) WHERE crypt_version > 0;
CREATE INDEX messages_reference_tags_idx ON messages USING gin (reference_tags) WHERE crypt_version > 0;
CREATE INDEX messages_crypt_key_idx ON messages (crypt_key_id) WHERE crypt_version > 0;
CREATE INDEX attachment_texts_tokens_idx ON attachment_texts USING gin (tokens) WHERE crypt_version > 0;
CREATE INDEX attachment_texts_crypt_key_idx ON attachment_texts (crypt_key_id) WHERE crypt_version > 0;
CREATE INDEX envelopes_rcpt_tokens_idx ON envelopes USING gin (rcpt_tokens) WHERE crypt_version > 0;
CREATE INDEX envelopes_crypt_key_idx ON envelopes (crypt_key_id) WHERE crypt_version > 0;

-- The thread key of 00013 with the tag of a sealed row's thread ID:
-- COALESCE(thread_id, thread_tag, sha256). It is the same key for every
-- plaintext row (thread_tag NULL). The table is locked above; DROP INDEX
-- CONCURRENTLY cannot run in goose's transaction (review gate: not
-- affected).
-- squawk-ignore require-concurrent-index-deletion
DROP INDEX messages_thread_idx;
CREATE INDEX messages_thread_idx ON messages ((COALESCE(thread_id, thread_tag, sha256)), sort_at DESC, sha256 DESC);

-- Whether store s is the account store of an account whose content
-- encryption is on. The account row is locked FOR KEY SHARE, which
-- conflicts with the FOR UPDATE that the end of a switch takes (part 3)
-- before it records on: a plaintext write either commits before that
-- transaction reads the store (which then is not all sealed, so it stays
-- enabling) or waits for it and then sees on. Writers lock their account
-- FOR KEY SHARE first anyway (lockAccountGroup), so for them this lock is
-- already held. Group stores and store 0 have no account.
-- +goose StatementBegin
CREATE FUNCTION content_store_on(s bigint) RETURNS boolean LANGUAGE plpgsql AS $$
DECLARE
    acc   bigint;
    state text;
BEGIN
    SELECT account_id INTO acc FROM message_stores WHERE id = s;
    IF acc IS NULL THEN
        RETURN false;
    END IF;
    SELECT content_encryption INTO state FROM accounts WHERE id = acc FOR KEY SHARE;
    RETURN state = 'on';
END $$;
-- +goose StatementEnd

-- The form of a row of table tbl in store s: a sealed row (v > 0) only in
-- an account store; a plaintext row (v = 0) not in the store of an account
-- whose content encryption is on. A store's account never changes
-- (message_stores_guard), so the first rule needs no lock.
-- +goose StatementBegin
CREATE FUNCTION content_form_guard(tbl text, s bigint, v smallint) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF v > 0 THEN
        IF NOT EXISTS (SELECT 1 FROM message_stores WHERE id = s AND account_id IS NOT NULL) THEN
            RAISE EXCEPTION 'a sealed row of % is only stored in an account''s own store, not in store %', tbl, s
                USING ERRCODE = 'check_violation';
        END IF;
    ELSIF content_store_on(s) THEN
        RAISE EXCEPTION 'plaintext content in % is refused in store %: its account''s content encryption is on', tbl, s
            USING ERRCODE = 'check_violation';
    END IF;
END $$;
-- +goose StatementEnd

-- messages and attachment_texts: the form rule on every written row, and
-- no store change of a sealed row: its sealed values are bound to the
-- store. A store change of a message row cascades to its attachment texts,
-- which this refuses for a sealed text as well.
-- +goose StatementBegin
CREATE FUNCTION content_row_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.store_id IS DISTINCT FROM OLD.store_id
       AND (OLD.crypt_version > 0 OR NEW.crypt_version > 0) THEN
        RAISE EXCEPTION 'a sealed row of % never changes store (store % to %)', TG_TABLE_NAME, OLD.store_id, NEW.store_id
            USING ERRCODE = 'check_violation';
    END IF;
    PERFORM content_form_guard(TG_TABLE_NAME, NEW.store_id, NEW.crypt_version);
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER messages_content_guard BEFORE INSERT OR UPDATE ON messages
    FOR EACH ROW EXECUTE FUNCTION content_row_guard();
CREATE TRIGGER attachment_texts_content_guard BEFORE INSERT OR UPDATE ON attachment_texts
    FOR EACH ROW EXECUTE FUNCTION content_row_guard();

-- envelopes: the form rule in the store of the envelope's location (the
-- store of the message row it is on). The location is locked FOR SHARE,
-- which conflicts with an update of its store: a store change either
-- commits first and is read here, or waits and then finds the envelope
-- (message_locations_content_guard).
-- +goose StatementBegin
CREATE FUNCTION envelopes_content_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    s bigint;
BEGIN
    SELECT store_id INTO s FROM message_locations WHERE id = NEW.location_id FOR SHARE;
    IF FOUND THEN
        PERFORM content_form_guard('envelopes', s, NEW.crypt_version);
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER envelopes_content_guard BEFORE INSERT OR UPDATE ON envelopes
    FOR EACH ROW EXECUTE FUNCTION envelopes_content_guard();

-- A sealed envelope is bound to its location, which stays in the store it
-- has: no store change of a location whose envelope is sealed.
-- +goose StatementBegin
CREATE FUNCTION message_locations_content_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM envelopes WHERE location_id = OLD.id AND crypt_version > 0) THEN
        RAISE EXCEPTION 'location % has a sealed envelope and never changes store (store % to %)', OLD.id, OLD.store_id, NEW.store_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER message_locations_content_guard BEFORE UPDATE OF store_id ON message_locations
    FOR EACH ROW WHEN (OLD.store_id IS DISTINCT FROM NEW.store_id)
    EXECUTE FUNCTION message_locations_content_guard();

-- account_store_for of 00048 with the condition of #22: an encrypted
-- account never goes onto a group store; it still enters its owner's group
-- (customer_group_entry), which fixes the group's deduplication setting.
-- +goose StatementBegin
CREATE FUNCTION account_store_for(owner bigint, account bigint, encrypted boolean) RETURNS bigint LANGUAGE plpgsql AS $$
DECLARE
    gid   bigint;
    dedup boolean;
    sid   bigint;
BEGIN
    IF owner IS NOT NULL THEN
        -- FOR SHARE, as in 00048.
        SELECT group_id INTO gid FROM users WHERE id = owner FOR SHARE;
        IF FOUND THEN
            dedup := customer_group_entry(gid);
            IF dedup IS DISTINCT FROM false AND NOT encrypted THEN
                SELECT id INTO STRICT sid FROM message_stores WHERE group_id = gid;
                RETURN sid;
            END IF;
        END IF;
    END IF;
    INSERT INTO message_stores (account_id) VALUES (account) RETURNING id INTO sid;
    RETURN sid;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION accounts_store_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.store_id IS NOT NULL THEN
        RAISE EXCEPTION 'the store of account % is chosen by account_store_for', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    NEW.store_id := account_store_for(NEW.owner_id, NEW.id, NEW.content_encryption <> 'off');
    RETURN NEW;
END $$;
-- +goose StatementEnd
-- Only accounts_store_insert, replaced above, called the two-argument
-- function; no client does (review gate: accepted).
-- squawk-ignore ban-drop-function
DROP FUNCTION account_store_for(bigint, bigint);

-- +goose Down
-- Sealed content and content keys have no place in the schema before;
-- refuse while any exist (goose then keeps everything).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM messages WHERE crypt_version > 0)
       OR EXISTS (SELECT 1 FROM attachment_texts WHERE crypt_version > 0)
       OR EXISTS (SELECT 1 FROM envelopes WHERE crypt_version > 0) THEN
        RAISE EXCEPTION 'sealed content exists; switch every account''s content encryption off before rolling back';
    END IF;
    IF EXISTS (SELECT 1 FROM content_keys) THEN
        RAISE EXCEPTION 'content keys exist; restore the backup from before the upgrade instead';
    END IF;
    IF EXISTS (SELECT 1 FROM accounts WHERE content_encryption <> 'off') THEN
        RAISE EXCEPTION 'an account''s content encryption is not off; switch it off before rolling back';
    END IF;
END $$;
-- +goose StatementEnd
LOCK TABLE messages, message_locations, attachment_texts, envelopes, accounts, message_stores
    IN ACCESS EXCLUSIVE MODE;

-- account_store_for and accounts_store_insert as 00048 created them.
-- +goose StatementBegin
CREATE FUNCTION account_store_for(owner bigint, account bigint) RETURNS bigint LANGUAGE plpgsql AS $$
DECLARE
    gid bigint;
    sid bigint;
BEGIN
    IF owner IS NOT NULL THEN
        -- FOR SHARE conflicts with every update of the owner's group:
        -- store.SetUserGroup's FOR UPDATE and a direct UPDATE's FOR NO
        -- KEY UPDATE. A move of the owner waits for the insert (and its
        -- deferred check then sees the account), and an insert waits for
        -- a move in flight and reads the new group.
        SELECT group_id INTO gid FROM users WHERE id = owner FOR SHARE;
        IF FOUND AND customer_group_entry(gid) IS DISTINCT FROM false THEN
            SELECT id INTO STRICT sid FROM message_stores WHERE group_id = gid;
            RETURN sid;
        END IF;
    END IF;
    INSERT INTO message_stores (account_id) VALUES (account) RETURNING id INTO sid;
    RETURN sid;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION accounts_store_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.store_id IS NOT NULL THEN
        RAISE EXCEPTION 'the store of account % is chosen by account_store_for', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    NEW.store_id := account_store_for(NEW.owner_id, NEW.id);
    RETURN NEW;
END $$;
-- +goose StatementEnd
DROP FUNCTION account_store_for(bigint, bigint, boolean);

DROP TRIGGER message_locations_content_guard ON message_locations;
DROP FUNCTION message_locations_content_guard();
DROP TRIGGER envelopes_content_guard ON envelopes;
DROP FUNCTION envelopes_content_guard();
DROP TRIGGER attachment_texts_content_guard ON attachment_texts;
DROP TRIGGER messages_content_guard ON messages;
DROP FUNCTION content_row_guard();
DROP FUNCTION content_form_guard(text, bigint, smallint);
DROP FUNCTION content_store_on(bigint);

DROP INDEX messages_thread_idx;
CREATE INDEX messages_thread_idx ON messages ((COALESCE(thread_id, sha256)), sort_at DESC, sha256 DESC);
DROP INDEX messages_tokens_idx;
DROP INDEX messages_id_tag_idx;
DROP INDEX messages_in_reply_to_tag_idx;
DROP INDEX messages_reference_tags_idx;
DROP INDEX messages_crypt_key_idx;
DROP INDEX attachment_texts_tokens_idx;
DROP INDEX attachment_texts_crypt_key_idx;
DROP INDEX envelopes_rcpt_tokens_idx;
DROP INDEX envelopes_crypt_key_idx;

ALTER TABLE envelopes DROP CONSTRAINT envelopes_crypt_form_check;
ALTER TABLE envelopes ALTER COLUMN mail_from SET NOT NULL,
    ALTER COLUMN rcpt_to SET NOT NULL,
    ALTER COLUMN rcpt_text SET NOT NULL;
ALTER TABLE envelopes DROP COLUMN rcpt_tokens, DROP COLUMN sealed, DROP COLUMN crypt_key_id, DROP COLUMN crypt_version;

ALTER TABLE attachment_texts DROP CONSTRAINT attachment_texts_crypt_form_check;
ALTER TABLE attachment_texts ADD CONSTRAINT attachment_texts_check
    CHECK ((body_text IS NULL) = (status NOT IN ('ok', 'truncated')));
ALTER TABLE attachment_texts DROP COLUMN tokens, DROP COLUMN sealed, DROP COLUMN crypt_key_id, DROP COLUMN crypt_version;

ALTER TABLE messages DROP CONSTRAINT messages_crypt_form_check;
ALTER TABLE messages DROP COLUMN thread_tag, DROP COLUMN reference_tags, DROP COLUMN in_reply_to_tag, DROP COLUMN id_tag,
    DROP COLUMN tokens, DROP COLUMN sealed_body, DROP COLUMN sealed_meta, DROP COLUMN crypt_key_id, DROP COLUMN crypt_version;

ALTER TABLE accounts DROP COLUMN content_encryption;

DROP TABLE content_keys;
DROP FUNCTION content_keys_guard();
