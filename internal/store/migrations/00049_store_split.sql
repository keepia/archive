-- +goose Up

-- Message stores, part 3 (keepia/archive#35): the storage split, the
-- choice for waiting groups and the separation of an account's storage.
-- See docs/development/architecture.md, "Message stores". New tables and
-- one index on messages; no table is rewritten.

-- The progress of the storage split (job store_split): one row. A run
-- starts by resetting it (started_at, the rows and bytes of retired
-- stores to examine) and ends by setting finished_at. ./ka status,
-- GET /api/status (admins) and the log show it.
CREATE TABLE store_split_state (
    id            BOOLEAN     PRIMARY KEY DEFAULT true CHECK (id),
    started_at    TIMESTAMPTZ,
    finished_at   TIMESTAMPTZ,
    rows_total    BIGINT      NOT NULL DEFAULT 0,
    bytes_total   BIGINT      NOT NULL DEFAULT 0,
    rows_examined BIGINT      NOT NULL DEFAULT 0,
    copies        BIGINT      NOT NULL DEFAULT 0,
    bytes_written BIGINT      NOT NULL DEFAULT 0,
    -- Rows whose file cannot be copied (missing or damaged): verify
    -- reports them; ./ka storage split runs the job again after a restore.
    skipped       BIGINT      NOT NULL DEFAULT 0,
    -- Rows put off because a deletion run or a message job holds them;
    -- the job takes them up again after a pause.
    deferred      BIGINT      NOT NULL DEFAULT 0
);
INSERT INTO store_split_state DEFAULT VALUES;

-- The copies and bytes of the current run per customer group (0: accounts
-- without a group), counted in the transaction of each copy: the run's end
-- writes one storage.split audit entry per group from them. A new run
-- starts with none; a run restarted before its end keeps them.
CREATE TABLE store_split_groups (
    group_id BIGINT PRIMARY KEY,
    copies   BIGINT NOT NULL DEFAULT 0,
    bytes    BIGINT NOT NULL DEFAULT 0
);

-- The GoBD export pages messages by archive_seq: a row's seq, or for a
-- copy of the split or a separation the seq of the row it was split from
-- (00048, split_from_seq). Building the index locks writes to messages
-- for its duration (docs/guide/operations.md, "One-time steps").
CREATE INDEX messages_archive_seq_idx ON messages ((coalesce(split_from_seq, seq)));

-- One row per store switch: an account that moved from its group's store
-- to a store of its own, by a separation (./ka user|account separate,
-- the API) or by the "not allowed" choice of a waiting group. The
-- separation job counts what it examined, moved, copied and skipped, and
-- sets finished_at when the account's storage is its own. Append-only
-- apart from the counters and finished_at (set once).
CREATE TABLE store_separations (
    id            BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id    BIGINT      NOT NULL,
    group_id      BIGINT,
    from_store    BIGINT      NOT NULL REFERENCES message_stores (id) ON DELETE RESTRICT,
    to_store      BIGINT      NOT NULL UNIQUE REFERENCES message_stores (id) ON DELETE RESTRICT,
    reason        TEXT        NOT NULL CHECK (reason IN ('separate', 'choice')),
    started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at   TIMESTAMPTZ,
    rows_examined BIGINT      NOT NULL DEFAULT 0 CHECK (rows_examined >= 0),
    moves         BIGINT      NOT NULL DEFAULT 0 CHECK (moves >= 0),
    copies        BIGINT      NOT NULL DEFAULT 0 CHECK (copies >= 0),
    skipped       BIGINT      NOT NULL DEFAULT 0 CHECK (skipped >= 0)
);
CREATE INDEX store_separations_account_idx ON store_separations (account_id, id);
CREATE INDEX store_separations_open_idx ON store_separations (id) WHERE finished_at IS NULL;

-- +goose StatementBegin
CREATE FUNCTION store_separations_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE'
       OR NEW.id IS DISTINCT FROM OLD.id OR NEW.account_id IS DISTINCT FROM OLD.account_id
       OR NEW.group_id IS DISTINCT FROM OLD.group_id OR NEW.from_store IS DISTINCT FROM OLD.from_store
       OR NEW.to_store IS DISTINCT FROM OLD.to_store OR NEW.reason IS DISTINCT FROM OLD.reason
       OR NEW.started_at IS DISTINCT FROM OLD.started_at
       OR (OLD.finished_at IS NOT NULL AND NEW.finished_at IS DISTINCT FROM OLD.finished_at) THEN
        RAISE EXCEPTION 'store_separations is append-only; only its counters change, and finished_at is set once'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER store_separations_append_only BEFORE UPDATE OR DELETE ON store_separations
    FOR EACH ROW EXECUTE FUNCTION store_separations_guard();

-- The store switch: account `account` moves from its group's store G to
-- a new store A of its own, in the caller's transaction, which holds the
-- blob lock shared (store.SwitchStore; finding 18 of the plan review). No
-- message row, file, seq or location changes: the account's locations
-- on rows of other stores become holdings of A, so its saves reuse those
-- rows until the jobs give A rows of its own (the split, the separation).
-- Lock order, as everywhere: the account; then the rows of retired stores
-- it has locations on, in hash order; then its locations; then holdings.
--   1. the account FOR UPDATE: waits for its saves (FOR KEY SHARE), and a
--      save that starts later reads A (a lookup made for G is refused
--      with ErrStoreChanged);
--   2. A;
--   3. the retired-store rows FOR NO KEY UPDATE: conflicts with the
--      location trigger's FOR SHARE and the jobs' FOR UPDATE, not with the
--      foreign key checks of other saves;
--   4. the account's locations FOR UPDATE: a deletion of one waits, and
--      afterwards releases A's holding instead of G's;
--   5. A's holdings: per hash, the account's locations on rows of G and of
--      retired stores; G's holdings of retired-store rows lose them;
--   6. accounts.store_id = A (accounts_store_update checks the step).
-- Returns A, or NULL when the account already writes into its own store
-- (or is gone).
-- +goose StatementBegin
CREATE FUNCTION store_switch(account bigint) RETURNS bigint LANGUAGE plpgsql AS $$
DECLARE
    g bigint;
    a bigint;
BEGIN
    SELECT x.store_id INTO g FROM accounts x WHERE x.id = account FOR UPDATE;
    IF NOT FOUND OR NOT EXISTS (SELECT 1 FROM message_stores s WHERE s.id = g AND s.group_id IS NOT NULL) THEN
        RETURN NULL;
    END IF;
    INSERT INTO message_stores (account_id) VALUES (account) RETURNING id INTO a;
    PERFORM 1 FROM messages m
    WHERE m.store_id IN (SELECT r.id FROM message_stores r WHERE r.retired_at IS NOT NULL)
      AND (m.store_id, m.sha256) IN (SELECT l.store_id, l.message_sha256 FROM message_locations l
                                     JOIN folders f ON f.id = l.folder_id WHERE f.account_id = account)
    ORDER BY m.sha256, m.store_id
    FOR NO KEY UPDATE OF m;
    PERFORM 1 FROM message_locations l JOIN folders f ON f.id = l.folder_id
    WHERE f.account_id = account
    ORDER BY l.id
    FOR UPDATE OF l;
    INSERT INTO store_holdings (store_id, sha256, row_store_id, locations)
    SELECT a, l.message_sha256, l.store_id, count(*)
    FROM message_locations l JOIN folders f ON f.id = l.folder_id
    WHERE f.account_id = account
    GROUP BY l.message_sha256, l.store_id;
    DELETE FROM store_holdings h
    USING (SELECT l.message_sha256 AS sha, l.store_id AS r, count(*) AS n
           FROM message_locations l JOIN folders f ON f.id = l.folder_id
           WHERE f.account_id = account AND l.store_id <> g
           GROUP BY l.message_sha256, l.store_id) x
    WHERE h.store_id = g AND h.sha256 = x.sha AND h.row_store_id = x.r AND h.locations <= x.n;
    UPDATE store_holdings h SET locations = h.locations - x.n
    FROM (SELECT l.message_sha256 AS sha, l.store_id AS r, count(*) AS n
          FROM message_locations l JOIN folders f ON f.id = l.folder_id
          WHERE f.account_id = account AND l.store_id <> g
          GROUP BY l.message_sha256, l.store_id) x
    WHERE h.store_id = g AND h.sha256 = x.sha AND h.row_store_id = x.r;
    UPDATE accounts SET store_id = a WHERE id = account;
    RETURN a;
END $$;
-- +goose StatementEnd

-- The split's first run, when a row of a retired store (store 0) has
-- more than one holding: it gives every further holder a copy of its own.
-- An instance without such a row (a new one) gets no job. serve and
-- worker queue it again at start while such a row exists; (kind, key)
-- keeps it one job.
INSERT INTO jobs (kind, key, priority, max_attempts)
SELECT 'store_split', 'v1', 100, 100
WHERE EXISTS (
    SELECT 1 FROM store_holdings a
    JOIN message_stores r ON r.id = a.row_store_id AND r.retired_at IS NOT NULL
    JOIN store_holdings b ON b.row_store_id = a.row_store_id AND b.sha256 = a.sha256 AND b.store_id > a.store_id)
ON CONFLICT (kind, key) DO NOTHING;

-- +goose Down

-- Copies the split made stay, and so do switched accounts: both are
-- valid states of part 2's schema. Only the jobs and the progress go.
DELETE FROM jobs WHERE kind IN ('store_split', 'store_separate');
DROP FUNCTION store_switch(bigint);
DROP TABLE store_separations;
DROP FUNCTION store_separations_guard();
DROP INDEX messages_archive_seq_idx;
DROP TABLE store_split_groups;
DROP TABLE store_split_state;
