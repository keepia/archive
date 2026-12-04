-- +goose Up

-- Message stores, part 2 (keepia/archive#35): every account writes into a
-- store of its own, or into the store of its customer group when the
-- group deduplicates. Rows of other stores are reused only through a
-- holding (store_holdings). See docs/development/architecture.md,
-- "Message stores".
--
-- The fill of store_holdings reads every location once; writers of the
-- tables below wait until the migration ends. docs/guide/operations.md,
-- "One-time steps", says to stop web and worker first. messages comes
-- first: a writer inserts a row before its foreign key check reads
-- message_stores, and the migration changes both.
LOCK TABLE messages, message_locations, customer_groups, users, accounts, message_stores IN ACCESS EXCLUSIVE MODE;

-- A store is retired once no account writes into it any more (store 0
-- from now on; a group store after a "not allowed" choice, part 3). Its
-- rows are reached only through holdings. retired_at is set once; nothing
-- else of a store ever changes.
ALTER TABLE message_stores ADD COLUMN retired_at TIMESTAMPTZ;
DROP TRIGGER message_stores_append_only ON message_stores;
UPDATE message_stores SET retired_at = now() WHERE id = 0;
-- One store per account and per group.
ALTER TABLE message_stores ADD CONSTRAINT message_stores_account_key UNIQUE (account_id);
ALTER TABLE message_stores ADD CONSTRAINT message_stores_group_key UNIQUE (group_id);
-- +goose StatementBegin
CREATE FUNCTION message_stores_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR NEW.id IS DISTINCT FROM OLD.id OR NEW.group_id IS DISTINCT FROM OLD.group_id
       OR NEW.account_id IS DISTINCT FROM OLD.account_id OR NEW.created_at IS DISTINCT FROM OLD.created_at
       OR OLD.retired_at IS NOT NULL OR NEW.retired_at IS NULL THEN
        RAISE EXCEPTION 'message_stores is append-only; only retired_at is set, once'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER message_stores_append_only BEFORE UPDATE OR DELETE ON message_stores
    FOR EACH ROW EXECUTE FUNCTION message_stores_guard();

-- The deduplication setting of a customer group. false (the default) or
-- true is chosen at setup and can be changed until the first account
-- enters the group, which sets deduplicate_fixed_at for good. NULL is a
-- group that had accounts before stores existed: it waits for the
-- operator's choice (part 3) and deduplicates inside the group until
-- then; no entry fixes it.
ALTER TABLE customer_groups ADD COLUMN deduplicate BOOLEAN DEFAULT false;
ALTER TABLE customer_groups ADD COLUMN deduplicate_fixed_at TIMESTAMPTZ;
ALTER TABLE customer_groups ADD CONSTRAINT customer_groups_deduplicate_check
    CHECK (deduplicate IS NOT NULL OR deduplicate_fixed_at IS NULL);

-- Groups with accounts (removed ones too) wait, each with a group store
-- that its accounts write into: inside the group nothing changes.
-- Accounts without an owner get a store each.
INSERT INTO message_stores (group_id)
SELECT g.id FROM customer_groups g
WHERE EXISTS (SELECT 1 FROM accounts a JOIN users u ON u.id = a.owner_id WHERE u.group_id = g.id)
ORDER BY g.id;
UPDATE customer_groups SET deduplicate = NULL
WHERE id IN (SELECT group_id FROM message_stores WHERE group_id IS NOT NULL);
INSERT INTO message_stores (account_id) SELECT id FROM accounts WHERE owner_id IS NULL ORDER BY id;

-- The store an account writes into, chosen by account_store_for (below).
ALTER TABLE accounts ADD COLUMN store_id BIGINT;
UPDATE accounts a SET store_id = coalesce(
    (SELECT s.id FROM users u JOIN message_stores s ON s.group_id = u.group_id WHERE u.id = a.owner_id),
    (SELECT s.id FROM message_stores s WHERE s.account_id = a.id));
-- accounts has a few rows per customer, all filled by the UPDATE above,
-- under the ACCESS EXCLUSIVE lock at the top (review gate: accepted).
-- squawk-ignore adding-not-nullable-field
ALTER TABLE accounts ALTER COLUMN store_id SET NOT NULL;
ALTER TABLE accounts ADD CONSTRAINT accounts_store_id_fkey FOREIGN KEY (store_id)
    REFERENCES message_stores (id) ON DELETE RESTRICT NOT VALID;
ALTER TABLE accounts VALIDATE CONSTRAINT accounts_store_id_fkey;

-- The row a copy made by the split of part 3 was copied from: its
-- archive_seq in a GoBD export. NULL for every other row.
ALTER TABLE messages ADD COLUMN split_from_seq BIGINT;

-- A holding: the accounts of store store_id have `locations` locations on
-- the row (row_store_id, sha256) of another store. A store reuses another
-- store's row only through a holding, and never has a holding and a row
-- of its own of one hash at once. Holdings come only from this migration
-- (the locations on store 0) and from a store switch (part 3); the
-- location trigger below keeps the count and removes a holding at 0.
CREATE TABLE store_holdings (
    store_id     BIGINT   NOT NULL REFERENCES message_stores (id) ON DELETE RESTRICT,
    sha256       CHAR(64) NOT NULL,
    row_store_id BIGINT   NOT NULL,
    locations    INT      NOT NULL CHECK (locations > 0),
    PRIMARY KEY (store_id, sha256),
    CHECK (row_store_id <> store_id)
);
INSERT INTO store_holdings (store_id, sha256, row_store_id, locations)
SELECT a.store_id, l.message_sha256, l.store_id, count(*)
FROM message_locations l
JOIN folders f ON f.id = l.folder_id
JOIN accounts a ON a.id = f.account_id
WHERE l.store_id <> a.store_id
GROUP BY a.store_id, l.message_sha256, l.store_id;
CREATE INDEX store_holdings_row_idx ON store_holdings (row_store_id, sha256);

-- The setting's rules. deduplicate changes only from NULL to a value
-- together with deduplicate_fixed_at (the choice of a waiting group), or
-- between true and false while the group is open; it never becomes NULL
-- again, and a new group never starts NULL. deduplicate_fixed_at is set
-- once and never changes.
-- +goose StatementBegin
CREATE FUNCTION customer_groups_deduplicate_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.deduplicate IS NULL OR NEW.deduplicate_fixed_at IS NOT NULL THEN
            RAISE EXCEPTION 'a new customer group starts with its deduplication setting chosen and open'
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.deduplicate_fixed_at IS NOT NULL
       AND (NEW.deduplicate IS DISTINCT FROM OLD.deduplicate
            OR NEW.deduplicate_fixed_at IS DISTINCT FROM OLD.deduplicate_fixed_at) THEN
        RAISE EXCEPTION 'the deduplication setting of customer group % is fixed', OLD.id
            USING ERRCODE = 'KA003';
    END IF;
    IF NEW.deduplicate IS NULL AND OLD.deduplicate IS NOT NULL THEN
        RAISE EXCEPTION 'the deduplication setting of customer group % cannot become undecided', OLD.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.deduplicate IS NULL AND NEW.deduplicate IS NOT NULL AND NEW.deduplicate_fixed_at IS NULL THEN
        RAISE EXCEPTION 'the choice for waiting customer group % is fixed when made', OLD.id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customer_groups_deduplicate_guard BEFORE INSERT OR UPDATE OF deduplicate, deduplicate_fixed_at
    ON customer_groups FOR EACH ROW EXECUTE FUNCTION customer_groups_deduplicate_guard();

-- A group that deduplicates has a store, made in the transaction that
-- sets the flag.
-- +goose StatementBegin
CREATE FUNCTION customer_groups_store() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.deduplicate THEN
        INSERT INTO message_stores (group_id) VALUES (NEW.id) ON CONFLICT (group_id) DO NOTHING;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customer_groups_store AFTER INSERT OR UPDATE OF deduplicate ON customer_groups
    FOR EACH ROW EXECUTE FUNCTION customer_groups_store();

-- An account enters a group: on insert, an owner change, a user's move,
-- the adoption. A chosen setting that is still open is fixed (the UPDATE
-- holds the group row FOR NO KEY UPDATE until the commit); otherwise the
-- group row is locked FOR SHARE. Both conflict with the UPDATE of a flag
-- change, so an entry and a flag change are serialized: an entry that
-- waited reads the committed flag, and a flag change that waited finds
-- the setting fixed. A waiting group (NULL) is never fixed. Returns the
-- group's setting. Callers have locked the user row first.
-- +goose StatementBegin
CREATE FUNCTION customer_group_entry(gid bigint) RETURNS boolean LANGUAGE plpgsql AS $$
DECLARE
    d boolean;
BEGIN
    UPDATE customer_groups SET deduplicate_fixed_at = now()
    WHERE id = gid AND deduplicate IS NOT NULL AND deduplicate_fixed_at IS NULL
    RETURNING deduplicate INTO d;
    IF FOUND THEN
        RETURN d;
    END IF;
    SELECT deduplicate INTO d FROM customer_groups WHERE id = gid FOR SHARE;
    RETURN d;
END $$;
-- +goose StatementEnd

-- The one decision that puts an account on a group store: the group's
-- store if the owner's group deduplicates or waits for its choice,
-- otherwise a new store of the account. Accounts without an owner always
-- get their own. Encrypted accounts (#22) add "and the account is not
-- encrypted" here, and nowhere else; the switch of part 3 is the only way
-- off a group store.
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
CREATE FUNCTION accounts_store_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.store_id IS NOT NULL THEN
        RAISE EXCEPTION 'the store of account % is chosen by account_store_for', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    NEW.store_id := account_store_for(NEW.owner_id, NEW.id);
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER accounts_store_insert BEFORE INSERT ON accounts
    FOR EACH ROW EXECUTE FUNCTION accounts_store_insert();

-- An account's store changes only by a store switch (part 3): from a
-- group store to the account's own store. An owner change into another
-- group (the adoption included) enters that group.
-- +goose StatementBegin
CREATE FUNCTION accounts_store_update() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    gid bigint;
BEGIN
    IF NEW.store_id IS DISTINCT FROM OLD.store_id AND NOT EXISTS (
        SELECT 1 FROM message_stores o, message_stores n
        WHERE o.id = OLD.store_id AND o.group_id IS NOT NULL
          AND n.id = NEW.store_id AND n.account_id = NEW.id) THEN
        RAISE EXCEPTION 'account % can only switch from its group store to its own store', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.owner_id IS DISTINCT FROM OLD.owner_id AND NEW.owner_id IS NOT NULL THEN
        -- FOR SHARE, as in account_store_for.
        SELECT group_id INTO gid FROM users WHERE id = NEW.owner_id FOR SHARE;
        IF FOUND AND (OLD.owner_id IS NULL
                      OR gid IS DISTINCT FROM (SELECT group_id FROM users WHERE id = OLD.owner_id)) THEN
            PERFORM customer_group_entry(gid);
        END IF;
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER accounts_store_update BEFORE UPDATE OF store_id, owner_id ON accounts
    FOR EACH ROW EXECUTE FUNCTION accounts_store_update();

-- A user with accounts that moves to another group enters it with them.
-- +goose StatementBegin
CREATE FUNCTION users_group_entry() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM accounts WHERE owner_id = NEW.id) THEN
        PERFORM customer_group_entry(NEW.group_id);
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER users_group_entry BEFORE UPDATE OF group_id ON users
    FOR EACH ROW WHEN (OLD.group_id IS DISTINCT FROM NEW.group_id)
    EXECUTE FUNCTION users_group_entry();

-- Why an account cannot move into group to_group, or NULL when it can.
-- 'separate' : it writes into the store of another group;
-- 'split'    : its own store holds a row that another store still shares
--              (a holding of a row of an active store, or of a row that
--              another store holds too). One range scan of the store's
--              holdings, with a probe for another holding per row.
-- +goose StatementBegin
CREATE FUNCTION account_move_blocker(account bigint, to_group bigint) RETURNS text LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN s.group_id IS NOT NULL AND s.group_id IS DISTINCT FROM to_group THEN 'separate'
        WHEN s.account_id IS NOT NULL AND EXISTS (
            SELECT 1 FROM store_holdings h
            JOIN message_stores r ON r.id = h.row_store_id
            WHERE h.store_id = s.id
              AND (r.retired_at IS NULL
                   OR EXISTS (SELECT 1 FROM store_holdings o
                              WHERE o.row_store_id = h.row_store_id AND o.sha256 = h.sha256
                                AND o.store_id <> h.store_id))) THEN 'split'
    END
    FROM accounts a JOIN message_stores s ON s.id = a.store_id
    WHERE a.id = account
$$;
-- +goose StatementEnd

-- Moves are checked at commit, like the shares (00034): an account leaves
-- its group (an owner change, its owner's move) only when its storage is
-- its own and shared with no other store. The adoption of an account
-- without an owner is not a move: it keeps its own store.
-- +goose StatementBegin
CREATE FUNCTION accounts_store_move() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    gid    bigint;
    reason text;
BEGIN
    SELECT group_id INTO gid FROM users WHERE id = NEW.owner_id;
    reason := account_move_blocker(NEW.id, gid);
    IF reason IS NOT NULL THEN
        RAISE EXCEPTION 'account % cannot leave its customer group: %', NEW.id, reason
            USING ERRCODE = 'KA002', HINT = reason;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION users_store_move() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    a      record;
    reason text;
BEGIN
    FOR a IN SELECT id FROM accounts WHERE owner_id = NEW.id ORDER BY id LOOP
        reason := account_move_blocker(a.id, NEW.group_id);
        IF reason IS NOT NULL THEN
            RAISE EXCEPTION 'account % cannot leave its customer group: %', a.id, reason
                USING ERRCODE = 'KA002', HINT = reason;
        END IF;
    END LOOP;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER accounts_store_move AFTER UPDATE OF owner_id ON accounts
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.owner_id IS NOT NULL AND OLD.owner_id IS DISTINCT FROM NEW.owner_id)
    EXECUTE FUNCTION accounts_store_move();
CREATE CONSTRAINT TRIGGER users_store_move AFTER UPDATE OF group_id ON users
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.group_id IS DISTINCT FROM NEW.group_id)
    EXECUTE FUNCTION users_store_move();

-- The locations keep the stores apart. For a location on row (R, h) of an
-- account whose store is S:
--   R = S: a new location is refused while S holds h through another row
--          (a store never has a row of its own and a holding at once);
--   R <> S: the row is locked FOR SHARE first (a split or separation that
--          holds it FOR UPDATE is waited for, and the next statement sees
--          what it committed), then S's holding of (R, h) counts the
--          location; without a holding the location is refused.
-- Both raise SQLSTATE KA001, which a save answers with a redo
-- (store.ErrStoreChanged). A location deleted or moved away from another
-- store's row is uncounted, and the holding goes at 0. AFTER triggers:
-- an upsert that ends as an update (UpsertLocation) inserts nothing and
-- counts nothing (finding 17 of the plan review).
-- +goose StatementBegin
CREATE FUNCTION location_store(folder bigint) RETURNS bigint LANGUAGE sql STABLE AS $$
    SELECT a.store_id FROM folders f JOIN accounts a ON a.id = f.account_id WHERE f.id = folder
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION location_hold(s bigint, r bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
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
CREATE FUNCTION location_release(s bigint, r bigint, sha bpchar) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM store_holdings WHERE store_id = s AND sha256 = sha AND row_store_id = r AND locations = 1;
    IF NOT FOUND THEN
        UPDATE store_holdings SET locations = locations - 1
        WHERE store_id = s AND sha256 = sha AND row_store_id = r;
    END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION message_locations_store_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    s bigint;
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        s := location_store(OLD.folder_id);
        IF s IS DISTINCT FROM OLD.store_id THEN
            PERFORM location_release(s, OLD.store_id, OLD.message_sha256);
        END IF;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        s := location_store(NEW.folder_id);
        IF s IS DISTINCT FROM NEW.store_id THEN
            PERFORM location_hold(s, NEW.store_id, NEW.message_sha256);
        ELSIF TG_OP = 'INSERT' AND EXISTS (SELECT 1 FROM store_holdings WHERE store_id = s AND sha256 = NEW.message_sha256) THEN
            RAISE EXCEPTION 'store % holds % through another row', s, NEW.message_sha256 USING ERRCODE = 'KA001';
        END IF;
        RETURN NEW;
    END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd
CREATE TRIGGER message_locations_store_guard AFTER INSERT OR DELETE OR UPDATE OF store_id, folder_id
    ON message_locations FOR EACH ROW EXECUTE FUNCTION message_locations_store_guard();

-- +goose Down

-- Only an archive whose every row is in store 0 goes back (goose then
-- keeps everything): the rows of the stores of part 2 have no place in
-- 1.8.0's keys.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM messages WHERE store_id <> 0) THEN
        RAISE EXCEPTION 'messages are stored outside the legacy store 0; restore the backup from before the upgrade instead';
    END IF;
END $$;
-- +goose StatementEnd
LOCK TABLE customer_groups, users, accounts, message_stores, message_locations IN ACCESS EXCLUSIVE MODE;

DROP TRIGGER message_locations_store_guard ON message_locations;
DROP FUNCTION message_locations_store_guard();
DROP FUNCTION location_release(bigint, bigint, bpchar);
DROP FUNCTION location_hold(bigint, bigint, bpchar);
DROP FUNCTION location_store(bigint);
DROP TRIGGER users_store_move ON users;
DROP TRIGGER accounts_store_move ON accounts;
DROP FUNCTION users_store_move();
DROP FUNCTION accounts_store_move();
DROP FUNCTION account_move_blocker(bigint, bigint);
DROP TRIGGER users_group_entry ON users;
DROP FUNCTION users_group_entry();
DROP TRIGGER accounts_store_update ON accounts;
DROP FUNCTION accounts_store_update();
DROP TRIGGER accounts_store_insert ON accounts;
DROP FUNCTION accounts_store_insert();
DROP FUNCTION account_store_for(bigint, bigint);
DROP FUNCTION customer_group_entry(bigint);
DROP TRIGGER customer_groups_store ON customer_groups;
DROP FUNCTION customer_groups_store();
DROP TRIGGER customer_groups_deduplicate_guard ON customer_groups;
DROP FUNCTION customer_groups_deduplicate_guard();

DROP TABLE store_holdings;
ALTER TABLE messages DROP COLUMN split_from_seq;
ALTER TABLE accounts DROP COLUMN store_id;
ALTER TABLE customer_groups DROP CONSTRAINT customer_groups_deduplicate_check;
ALTER TABLE customer_groups DROP COLUMN deduplicate_fixed_at;
ALTER TABLE customer_groups DROP COLUMN deduplicate;

-- The stores of part 2 hold no row any more (checked above); part 1 knew
-- only store 0.
DROP TRIGGER message_stores_append_only ON message_stores;
DROP FUNCTION message_stores_guard();
DELETE FROM message_stores WHERE id <> 0;
ALTER TABLE message_stores DROP CONSTRAINT message_stores_group_key;
ALTER TABLE message_stores DROP CONSTRAINT message_stores_account_key;
ALTER TABLE message_stores DROP COLUMN retired_at;
CREATE TRIGGER message_stores_append_only BEFORE UPDATE OR DELETE ON message_stores
    FOR EACH ROW EXECUTE FUNCTION refuse_change();
