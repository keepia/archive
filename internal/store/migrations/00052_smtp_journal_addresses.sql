-- +goose Up

-- Journal addresses of smtp accounts (keepia/archive#21, part 1): a second
-- kind of SMTP credential. A login secret ('login') is what a mail server
-- logs in with; a journal address ('journal') is what Exchange Online
-- delivers to without a login, and its local part is the secret. Both keep
-- only the SHA-256 and the last 4 characters. One never stands in for the
-- other, and each kind has its own current row, so "at most two usable"
-- holds per kind.
--
-- The default is a constant: no table rewrite. The table holds a few rows
-- per smtp account.
ALTER TABLE smtp_credentials
    ADD COLUMN kind TEXT NOT NULL DEFAULT 'login' CHECK (kind IN ('login', 'journal'));
-- The ALTER above already holds the table ACCESS EXCLUSIVE until the
-- migration ends, the table is small, and DROP INDEX CONCURRENTLY is not
-- possible in goose's transaction (review gate: not affected).
-- squawk-ignore require-concurrent-index-deletion
DROP INDEX smtp_credentials_current_idx;
CREATE UNIQUE INDEX smtp_credentials_current_idx ON smtp_credentials (account_id, kind)
    WHERE expires_at IS NULL AND revoked_at IS NULL;

-- +goose Down
-- Journal rows, revoked and expired ones included, would become login
-- secrets; refuse while any exist (goose then keeps the column). They are
-- kept until their account is purged.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM smtp_credentials WHERE kind = 'journal') THEN
        RAISE EXCEPTION 'journal addresses exist; remove and purge their smtp accounts before rolling back';
    END IF;
END $$;
-- +goose StatementEnd
DROP INDEX smtp_credentials_current_idx;
ALTER TABLE smtp_credentials DROP COLUMN kind;
CREATE UNIQUE INDEX smtp_credentials_current_idx ON smtp_credentials (account_id)
    WHERE expires_at IS NULL AND revoked_at IS NULL;
