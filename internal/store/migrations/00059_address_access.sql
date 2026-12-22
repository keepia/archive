-- +goose Up

-- Access by address (pklnx/archivum#128, part 2): the owner of an smtp
-- (journal) account lets a user of their customer group read the journal
-- mail whose envelope names an address, received inside a period of whole
-- days in UTC. One row per (journal account, reader, address, period).
-- The rows are read per request (store.ViewerScope), so removing one ends
-- the access on the reader's next request. See
-- docs/development/architecture.md, "Access by address", and
-- docs/reference/security.md, "Access by address".
CREATE TABLE address_access (
    id          BIGSERIAL   PRIMARY KEY,
    account_id  BIGINT      NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    user_id     BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- Printable ASCII, exactly one @, lower case, none of <>",;\ (the
    -- form store.NormalizeAddress and store.ValidateAccessAddress give).
    address     TEXT        NOT NULL CHECK (address ~ '^[!-~]{1,64}@[!-~]{1,253}$'
                                            AND address !~ '@.*@'
                                            AND address = lower(address)
                                            AND address !~ '[<>",;\\]'),
    -- Whole days in UTC: mail received from 00:00 UTC of valid_from up to
    -- the end of valid_until (inclusive); NULL is an open end.
    valid_from  DATE        NOT NULL,
    valid_until DATE        CHECK (valid_until IS NULL OR valid_until >= valid_from),
    -- Who keeps the row: 'manual' (the owner). A later step may add
    -- addresses from an identity provider.
    source      TEXT        NOT NULL DEFAULT 'manual' CHECK (source IN ('manual')),
    created_by  BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    changed_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX address_access_user_idx ON address_access (user_id, account_id);
CREATE INDEX address_access_account_idx ON address_access (account_id, address);
CREATE INDEX address_access_created_by_idx ON address_access (created_by) WHERE created_by IS NOT NULL;

-- A row names an smtp account, a reader who is neither an auditor nor the
-- account's owner, and both in the same customer group. The owner's and
-- the reader's rows are locked FOR SHARE (in id order) until the commit,
-- as for shares (00034): a concurrent group change of either waits. A
-- period change names neither and skips the check (UPDATE OF account_id,
-- user_id): it would take the reader's row while holding the entry, the
-- reverse of a group change, whose trigger deletes the entry while
-- holding the user row (TestAddressChangeVsGroupChange).
-- +goose StatementBegin
CREATE FUNCTION address_access_check() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    owner        BIGINT;
    acc_kind     TEXT;
    owner_group  BIGINT;
    reader_group BIGINT;
    auditor      BOOLEAN;
BEGIN
    SELECT owner_id, kind INTO owner, acc_kind FROM accounts WHERE id = NEW.account_id;
    IF NOT FOUND THEN
        RETURN NEW; -- the foreign key refuses it
    END IF;
    IF acc_kind IS DISTINCT FROM 'smtp' THEN
        RAISE EXCEPTION 'access by address needs an smtp account, not account %', NEW.account_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF owner IS NULL OR owner = NEW.user_id THEN
        RAISE EXCEPTION 'user % owns account % or the account has no owner', NEW.user_id, NEW.account_id
            USING ERRCODE = 'check_violation';
    END IF;
    PERFORM 1 FROM users WHERE id IN (owner, NEW.user_id) ORDER BY id FOR SHARE;
    SELECT group_id, is_auditor INTO reader_group, auditor FROM users WHERE id = NEW.user_id;
    IF NOT FOUND THEN
        RETURN NEW; -- the foreign key refuses it
    END IF;
    IF auditor THEN
        RAISE EXCEPTION 'user % is an auditor', NEW.user_id
            USING ERRCODE = 'check_violation';
    END IF;
    SELECT group_id INTO owner_group FROM users WHERE id = owner;
    IF owner_group IS DISTINCT FROM reader_group THEN
        RAISE EXCEPTION 'account % and user % are not in the same customer group', NEW.account_id, NEW.user_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER address_access_check BEFORE INSERT OR UPDATE OF account_id, user_id ON address_access
    FOR EACH ROW EXECUTE FUNCTION address_access_check();

-- A group change of a user and an owner change of an account end every
-- row that would then cross groups or name the account's owner as its
-- reader, in the statement that makes the change. The ended rows are
-- added, as JSON, to the transaction's setting archivum.address_access_ended,
-- which the store puts into the change's audit entry
-- (store.addressAccessEndedDetail). These triggers keep the store's group
-- change and account move unchanged.
-- +goose StatementBegin
CREATE FUNCTION address_access_end_crossing(by_user BIGINT, by_account BIGINT) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    ended JSONB;
    seen  TEXT;
BEGIN
    WITH gone AS (
        DELETE FROM address_access x
        USING accounts a, users o, users r
        WHERE a.id = x.account_id AND r.id = x.user_id AND o.id = a.owner_id
          AND (x.user_id = by_user OR a.owner_id = by_user OR x.account_id = by_account)
          AND (o.group_id IS DISTINCT FROM r.group_id OR x.user_id = a.owner_id)
        RETURNING x.id, a.name AS account, o.name AS owner, r.name AS reader, x.address
    )
    SELECT jsonb_agg(jsonb_build_object('entry', id, 'account', account, 'owner', owner,
                                        'user', reader, 'address', address) ORDER BY id)
    INTO ended FROM gone;
    IF ended IS NULL THEN
        RETURN;
    END IF;
    seen := current_setting('archivum.address_access_ended', true);
    IF seen IS NOT NULL AND seen <> '' THEN
        ended := seen::jsonb || ended;
    END IF;
    PERFORM set_config('archivum.address_access_ended', ended::text, true);
END
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION users_address_access_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM address_access_end_crossing(NEW.id, NULL);
    RETURN NULL;
END
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION accounts_address_access_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM address_access_end_crossing(NULL, NEW.id);
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER users_address_access_end AFTER UPDATE OF group_id ON users
    FOR EACH ROW WHEN (OLD.group_id IS DISTINCT FROM NEW.group_id)
    EXECUTE FUNCTION users_address_access_end();
CREATE TRIGGER accounts_address_access_end AFTER UPDATE OF owner_id ON accounts
    FOR EACH ROW WHEN (OLD.owner_id IS DISTINCT FROM NEW.owner_id)
    EXECUTE FUNCTION accounts_address_access_end();

-- And at the commit, whatever wrote the rows: no row crosses groups or
-- names the account's owner as its reader.
-- +goose StatementBegin
CREATE FUNCTION users_address_access_same_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM address_access x
        JOIN accounts a ON a.id = x.account_id
        LEFT JOIN users o ON o.id = a.owner_id
        JOIN users r ON r.id = x.user_id
        WHERE (x.user_id = NEW.id OR a.owner_id = NEW.id)
          AND (o.group_id IS DISTINCT FROM r.group_id OR x.user_id = a.owner_id)
    ) THEN
        RAISE EXCEPTION 'access by address of user % would cross customer groups', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION accounts_address_access_same_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM address_access x
        LEFT JOIN users o ON o.id = NEW.owner_id
        JOIN users r ON r.id = x.user_id
        WHERE x.account_id = NEW.id
          AND (o.group_id IS DISTINCT FROM r.group_id OR x.user_id = NEW.owner_id)
    ) THEN
        RAISE EXCEPTION 'access by address of account % would cross customer groups', NEW.id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER users_address_access_same_group AFTER UPDATE OF group_id ON users
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.group_id IS DISTINCT FROM NEW.group_id)
    EXECUTE FUNCTION users_address_access_same_group();
CREATE CONSTRAINT TRIGGER accounts_address_access_same_group AFTER UPDATE OF owner_id ON accounts
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.owner_id IS DISTINCT FROM NEW.owner_id)
    EXECUTE FUNCTION accounts_address_access_same_group();

-- The address arm of the scope predicate: the location's envelope names
-- one of the scope's addresses of its account, received inside that
-- address's period [valid_from, valid_until). The arrays are parallel, one
-- element per (entry, key): the address for a plaintext envelope, its tag
-- under each open content key for a sealed one (store.addressParams); the
-- times are the entry's days turned into instants. An envelope without
-- keys matches nothing (key = ANY (NULL) is NULL). Not inlinable (a
-- subquery); every query checks the cheap
-- account = ANY (scope_address_accounts) first. COST 10000 makes the
-- planner check the few candidate messages' locations by hash instead of
-- hashing every location of the journal through this call
-- (TestAddressScopeCost: the 100-entry reader's folder counts fell from
-- 102 ms to 9 ms on 20,000 envelopes). Every location predicate calls it
-- in one canonical form (TestScopePredicateComplete).
CREATE FUNCTION scope_address_granted(loc bigint, account bigint,
        accounts bigint[], keys text[], froms timestamptz[], untils timestamptz[])
RETURNS boolean LANGUAGE sql STABLE PARALLEL SAFE COST 10000
RETURN EXISTS (
    SELECT 1 FROM envelopes e
    CROSS JOIN unnest(accounts, keys, froms, untils) AS g (account_id, key, valid_from, valid_until)
    WHERE e.location_id = loc
      AND g.account_id = account
      AND e.received_at >= g.valid_from
      AND (g.valid_until IS NULL OR e.received_at < g.valid_until)
      AND g.key = ANY (e.addr_keys));

-- +goose Down

-- Every row is lost; for development only, like the other Down steps.
DROP FUNCTION scope_address_granted(bigint, bigint, bigint[], text[], timestamptz[], timestamptz[]);
DROP TRIGGER accounts_address_access_same_group ON accounts;
DROP TRIGGER users_address_access_same_group ON users;
DROP TRIGGER accounts_address_access_end ON accounts;
DROP TRIGGER users_address_access_end ON users;
DROP FUNCTION accounts_address_access_same_group();
DROP FUNCTION users_address_access_same_group();
DROP FUNCTION accounts_address_access_end();
DROP FUNCTION users_address_access_end();
DROP FUNCTION address_access_end_crossing(BIGINT, BIGINT);
DROP TABLE address_access;
DROP FUNCTION address_access_check();
