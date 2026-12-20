-- +goose Up

-- Content encryption per account, the rights and the group settings
-- (keepia/archive#22, part 3b; keepia/archive#110): a customer group's
-- encryption default for new accounts and its lock on switching off, the
-- default applied where a new account's store is chosen, and the reseal
-- runs of `encryption rekey`. See docs/development/architecture.md,
-- "Content encryption".
--
-- Two columns with constant defaults (no rewrite), one function replaced
-- and one CHECK replaced; no table is scanned except content_crypt_runs
-- for the new CHECK.

-- encryption_default: a new account of a user of the group starts with
-- its content encryption on (accounts_store_insert, below). It applies
-- only to accounts created while it is on; an account without an owner
-- has no group. encryption_locked: switching off is refused for every
-- account whose owner is in the group (store.SwitchContentEncryption reads
-- it under FOR SHARE); a switch off already running finishes. Both start
-- off, so nothing changes for existing groups and their accounts.
ALTER TABLE customer_groups ADD COLUMN encryption_default BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE customer_groups ADD COLUMN encryption_locked BOOLEAN NOT NULL DEFAULT false;

-- accounts_store_insert of 00053 with the group default: before the store
-- is chosen, the owner's group is entered (customer_group_entry, the
-- strongest lock the insert takes on it, first, so that a second read
-- never has to upgrade a lock) and read FOR SHARE. That lock conflicts
-- with store.SetGroupEncryption's FOR UPDATE, so a default changed in
-- flight is seen whole or not at all, and the users row FOR SHARE with a
-- move of the owner to another group (the order of account_store_for).
-- With the default on, the account starts on: account_store_for then
-- gives it its own store, also in a deduplicating group. A new account
-- has no rows, so no job is queued. An account inserted with its content
-- encryption already on keeps it; an account without an owner, and one
-- adopted later, keep the state they have.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION accounts_store_insert() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    gid bigint;
    def boolean;
BEGIN
    IF NEW.store_id IS NOT NULL THEN
        RAISE EXCEPTION 'the store of account % is chosen by account_store_for', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.owner_id IS NOT NULL AND NEW.content_encryption = 'off' THEN
        SELECT group_id INTO gid FROM users WHERE id = NEW.owner_id FOR SHARE;
        IF FOUND AND gid IS NOT NULL THEN
            PERFORM customer_group_entry(gid);
            SELECT encryption_default INTO def FROM customer_groups WHERE id = gid FOR SHARE;
            IF def THEN
                NEW.content_encryption := 'on';
            END IF;
        END IF;
    END IF;
    NEW.store_id := account_store_for(NEW.owner_id, NEW.id, NEW.content_encryption <> 'off');
    RETURN NEW;
END $$;
-- +goose StatementEnd

-- A run of the job content_crypt that seals an account's rows again under
-- the current content key after `encryption rekey` created a new one: the
-- account stays on meanwhile. content_crypt_runs_direction_check is the
-- name PostgreSQL gave the CHECK of 00054.
ALTER TABLE content_crypt_runs DROP CONSTRAINT content_crypt_runs_direction_check;
ALTER TABLE content_crypt_runs ADD CONSTRAINT content_crypt_runs_direction_check
    CHECK (direction IN ('on', 'off', 'reseal'));

-- +goose Down
-- A reseal run that has not ended would lose its record; refuse while one
-- is open (goose then keeps everything). Ended ones stay: the CHECK of
-- 00054 comes back NOT VALID, so they are kept and no new one is written.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM content_crypt_runs WHERE direction = 'reseal' AND finished_at IS NULL) THEN
        RAISE EXCEPTION 'a reseal of content encryption has not ended; let the worker finish it before rolling back';
    END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE content_crypt_runs DROP CONSTRAINT content_crypt_runs_direction_check;
ALTER TABLE content_crypt_runs ADD CONSTRAINT content_crypt_runs_direction_check
    CHECK (direction IN ('on', 'off')) NOT VALID;

-- accounts_store_insert as 00053 left it. Accounts the default made
-- encrypted stay as they are.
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

ALTER TABLE customer_groups DROP COLUMN encryption_locked;
ALTER TABLE customer_groups DROP COLUMN encryption_default;
