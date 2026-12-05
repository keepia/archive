-- +goose Up

-- OAuth accounts (keepia/archive#3, part 3): an IMAP account that signs in
-- with Microsoft or Google instead of a password. New columns without a
-- default or with a constant one, so the table is not rewritten; the
-- checks read the rows once.
--
-- auth: how the account signs in. oauth_provider: 'microsoft' or 'google'.
-- oauth_subject: the provider's stable identity of the mailbox (Google
-- sub; Microsoft tid/oid), so a reconnect cannot point the account at
-- another mailbox. oauth_token_enc: the refresh token and its scope,
-- sealed with the secret key and the account ID under a seal context of
-- its own (internal/archive/credentials.go), NULL once the account is
-- removed. oauth_refused_at: when the provider first refused the stored
-- grant (the account needs a reconnect); set by a compare-and-swap on the
-- refused token, cleared by any successful refresh. None of these change
-- accounts.version: a sync writes only the token and refusal columns.
ALTER TABLE accounts
    ADD COLUMN auth             TEXT NOT NULL DEFAULT 'password',
    ADD COLUMN oauth_provider   TEXT,
    ADD COLUMN oauth_subject    TEXT,
    ADD COLUMN oauth_token_enc  BYTEA,
    ADD COLUMN oauth_refused_at TIMESTAMPTZ;
ALTER TABLE accounts
    ADD CONSTRAINT accounts_auth_check CHECK (auth IN ('password', 'oauth2')),
    -- OAuth if and only if a provider is set.
    ADD CONSTRAINT accounts_oauth_provider_check
        CHECK ((auth = 'oauth2') = (oauth_provider IS NOT NULL) AND (oauth_provider IS NULL OR oauth_provider IN ('microsoft', 'google'))),
    -- An OAuth account is an IMAP account, has no password (the column is
    -- NOT NULL; removal writes the same empty value) and a subject.
    ADD CONSTRAINT accounts_oauth_imap_check CHECK (auth = 'password' OR kind = 'imap'),
    ADD CONSTRAINT accounts_oauth_password_check CHECK (auth = 'password' OR password_enc = ''::bytea),
    ADD CONSTRAINT accounts_oauth_subject_check
        CHECK (auth = 'password' OR (oauth_subject IS NOT NULL AND oauth_subject <> '')),
    -- A password account has none of the OAuth values.
    ADD CONSTRAINT accounts_password_no_oauth_check
        CHECK (auth = 'oauth2' OR (oauth_subject IS NULL AND oauth_token_enc IS NULL AND oauth_refused_at IS NULL));

-- A sign-in in progress (part 4 uses it), like webauthn_ceremonies: the
-- id is the SHA-256 of the state the browser carries, which is never
-- stored. account_id is set for a reconnect or a switch of a password
-- account. verifier_enc is the sealed PKCE verifier; token_enc, subject
-- and username are set when the sign-in comes back, for saving a new
-- account. A flow expires after 10 minutes and is used once (deleted);
-- expired flows are deleted when a flow begins, which also allows at most
-- 5 open flows per user and 1000 in total.
CREATE TABLE oauth_flows (
    id           BYTEA       PRIMARY KEY CHECK (length(id) = 32),
    user_id      BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    account_id   BIGINT      REFERENCES accounts (id) ON DELETE CASCADE,
    provider     TEXT        NOT NULL CHECK (provider IN ('microsoft', 'google')),
    verifier_enc BYTEA       NOT NULL,
    token_enc    BYTEA,
    subject      TEXT,
    username     TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL,
    CHECK (expires_at > created_at AND expires_at <= created_at + interval '10 minutes'),
    CHECK ((token_enc IS NULL) = (subject IS NULL) AND (token_enc IS NULL) = (username IS NULL))
);
CREATE INDEX oauth_flows_user_idx ON oauth_flows (user_id);
CREATE INDEX oauth_flows_account_idx ON oauth_flows (account_id);
CREATE INDEX oauth_flows_expires_idx ON oauth_flows (expires_at);

-- +goose Down
-- OAuth accounts would become password accounts without a password;
-- refuse while any exist, removed ones included (goose then keeps the
-- columns).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM accounts WHERE auth = 'oauth2') THEN
        RAISE EXCEPTION 'OAuth accounts exist; delete them before rolling back';
    END IF;
END $$;
-- +goose StatementEnd
DROP TABLE oauth_flows;
ALTER TABLE accounts
    DROP CONSTRAINT accounts_password_no_oauth_check,
    DROP CONSTRAINT accounts_oauth_subject_check,
    DROP CONSTRAINT accounts_oauth_password_check,
    DROP CONSTRAINT accounts_oauth_imap_check,
    DROP CONSTRAINT accounts_oauth_provider_check,
    DROP CONSTRAINT accounts_auth_check,
    DROP COLUMN oauth_refused_at,
    DROP COLUMN oauth_token_enc,
    DROP COLUMN oauth_subject,
    DROP COLUMN oauth_provider,
    DROP COLUMN auth;
