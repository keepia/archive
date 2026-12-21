-- +goose Up

-- Device sign-in for native clients (pklnx/archivum#184): the
-- authorization code grant with PKCE and a loopback redirect (RFC 8252).
-- Only SHA-256 hashes of tokens and codes are stored.

-- A signed-in device of a user (a native client).
CREATE TABLE devices (
    id                 BIGSERIAL   PRIMARY KEY,
    user_id            BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    client             TEXT        NOT NULL CHECK (client IN ('archivum-mac', 'archivum-windows')),
    name               TEXT        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 64),
    scopes             TEXT[]      NOT NULL CHECK (cardinality(scopes) >= 1
                                     AND scopes <@ ARRAY['read', 'sync', 'annotate']::text[]),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at       TIMESTAMPTZ,
    -- The one current access token; a refresh replaces it.
    access_hash        BYTEA       NOT NULL UNIQUE CHECK (length(access_hash) = 32),
    access_expires_at  TIMESTAMPTZ NOT NULL,
    -- Sliding: every refresh moves it to now + 60 days.
    refresh_expires_at TIMESTAMPTZ NOT NULL,
    revoked_at         TIMESTAMPTZ,
    -- Who revoked it: the owner, an admin, or NULL for the device itself,
    -- the CLI, a reuse and a revoking user who was removed later.
    revoked_by         BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    revoke_reason      TEXT        CHECK (revoke_reason IN ('user', 'admin', 'device',
                                     'password_reset', 'password_change', 'passkey_removed',
                                     '2fa_reset', '2fa_disable', 'refresh_reuse', 'code_reuse')),
    CHECK ((revoked_at IS NULL) = (revoke_reason IS NULL)),
    CHECK (access_expires_at > created_at AND refresh_expires_at > created_at)
);
CREATE INDEX devices_user_id_idx ON devices (user_id);

-- Every refresh token a device was given, so that a rotated one presented
-- again is recognized (reuse revokes the device). Exactly one current
-- (rotated_at IS NULL) per device. Rows go at their own expiry.
CREATE TABLE device_refresh_tokens (
    hash       BYTEA       PRIMARY KEY CHECK (length(hash) = 32),
    device_id  BIGINT      NOT NULL REFERENCES devices (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at > created_at),
    rotated_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX device_refresh_tokens_current_idx ON device_refresh_tokens (device_id) WHERE rotated_at IS NULL;
CREATE INDEX device_refresh_tokens_device_idx ON device_refresh_tokens (device_id);
CREATE INDEX device_refresh_tokens_expires_idx ON device_refresh_tokens (expires_at);

-- A confirmed sign-in waiting for the client's token request: the code is
-- single use and valid 60 seconds. A row with device_id NULL is
-- unexchanged (unused, or used up by a failed check) and is deleted by
-- every hook that signs out the user's devices. An exchanged row
-- (device_id set) stays until it expires, so a second use of the code is
-- recognized.
CREATE TABLE device_authorizations (
    code_hash      BYTEA       PRIMARY KEY CHECK (length(code_hash) = 32),
    user_id        BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    client         TEXT        NOT NULL CHECK (client IN ('archivum-mac', 'archivum-windows')),
    name           TEXT        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 64),
    scopes         TEXT[]      NOT NULL CHECK (cardinality(scopes) >= 1
                                 AND scopes <@ ARRAY['read', 'sync', 'annotate']::text[]),
    redirect_uri   TEXT        NOT NULL CHECK (char_length(redirect_uri) <= 64),
    code_challenge TEXT        NOT NULL CHECK (code_challenge ~ '^[A-Za-z0-9_-]{43}$'),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at     TIMESTAMPTZ NOT NULL CHECK (expires_at > created_at AND expires_at <= created_at + interval '2 minutes'),
    used_at        TIMESTAMPTZ,
    device_id      BIGINT      REFERENCES devices (id) ON DELETE CASCADE
);
CREATE INDEX device_authorizations_user_idx ON device_authorizations (user_id);
CREATE INDEX device_authorizations_expires_idx ON device_authorizations (expires_at);
CREATE INDEX device_authorizations_device_idx ON device_authorizations (device_id);

-- The passkey step-up of the device confirm page: a ceremony bound to the
-- logged-in user (user_id set, name NULL; the existing pairing check holds).
ALTER TABLE webauthn_ceremonies DROP CONSTRAINT webauthn_ceremonies_kind_check;
ALTER TABLE webauthn_ceremonies ADD CONSTRAINT webauthn_ceremonies_kind_check
    CHECK (kind IN ('register', 'login', 'stepup'));
ALTER TABLE webauthn_ceremonies ADD CONSTRAINT webauthn_ceremonies_stepup_check
    CHECK (kind <> 'stepup' OR (user_id IS NOT NULL AND name IS NULL));

-- Requests with a device token are recorded with actor 'device'. The
-- columns are nullable without a default and the checks NOT VALID, so the
-- partitioned log is neither rewritten nor scanned: every existing row
-- satisfies them (the old actor check was narrower, and no row has a
-- device). They stay NOT VALID.
ALTER TABLE audit_log ADD COLUMN device_id BIGINT;
ALTER TABLE audit_log ADD COLUMN device_name TEXT;
ALTER TABLE audit_log DROP CONSTRAINT audit_log_actor_check;
ALTER TABLE audit_log ADD CONSTRAINT audit_log_actor_check
    CHECK (actor IN ('session', 'api_key', 'cli', 'device')) NOT VALID;
ALTER TABLE audit_log ADD CONSTRAINT audit_log_device_check
    CHECK ((actor = 'device') = (device_id IS NOT NULL)) NOT VALID;
-- A device name only on a device's entry, so that Down's DROP COLUMN can
-- never drop a name from another row of the append-only log.
ALTER TABLE audit_log ADD CONSTRAINT audit_log_device_name_check
    CHECK (device_name IS NULL OR actor = 'device') NOT VALID;

-- +goose Down

-- The log is append-only: entries of devices cannot be removed, and the
-- old schema cannot hold them.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM audit_log WHERE actor = 'device') THEN
        RAISE EXCEPTION 'the audit log has entries of devices; this database cannot go back before device sign-in';
    END IF;
END $$;
-- +goose StatementEnd

-- By the checks above no other row carries device_id or device_name, so
-- dropping the columns loses nothing. The old actor check is restored NOT
-- VALID, so Down does not scan the log under an ACCESS EXCLUSIVE lock
-- either (every row satisfies it, as just checked).
ALTER TABLE audit_log DROP CONSTRAINT audit_log_device_name_check;
ALTER TABLE audit_log DROP CONSTRAINT audit_log_device_check;
ALTER TABLE audit_log DROP CONSTRAINT audit_log_actor_check;
ALTER TABLE audit_log ADD CONSTRAINT audit_log_actor_check
    CHECK (actor IN ('session', 'api_key', 'cli')) NOT VALID;
ALTER TABLE audit_log DROP COLUMN device_name;
ALTER TABLE audit_log DROP COLUMN device_id;

DELETE FROM webauthn_ceremonies WHERE kind = 'stepup';
ALTER TABLE webauthn_ceremonies DROP CONSTRAINT webauthn_ceremonies_stepup_check;
ALTER TABLE webauthn_ceremonies DROP CONSTRAINT webauthn_ceremonies_kind_check;
ALTER TABLE webauthn_ceremonies ADD CONSTRAINT webauthn_ceremonies_kind_check
    CHECK (kind IN ('register', 'login'));

DROP TABLE device_authorizations;
DROP TABLE device_refresh_tokens;
DROP TABLE devices;
