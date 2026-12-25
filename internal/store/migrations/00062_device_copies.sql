-- +goose Up

-- Devices: a lost answer to a refresh, and why a sign-in ended
-- (pklnx/archivum#283, part 1 of pklnx/archivum#270). Every column is
-- nullable or has a constant default, so no table is rewritten.

-- The refresh token this one was issued for. While the pair issued last is
-- unused, that token is accepted once more (store.RefreshDevice). NULL for
-- the token of a sign-in and for every token from before this migration:
-- those keep the strict rule.
ALTER TABLE device_refresh_tokens ADD COLUMN replaces BYTEA CHECK (length(replaces) = 32);

-- True from a refresh until the first request with the new access token.
ALTER TABLE devices ADD COLUMN access_unused BOOLEAN NOT NULL DEFAULT false;

-- The refresh tokens of removed users until they expire, so that an app
-- learns that it has to delete its offline copy. No name, no user, no
-- device. Rows go at their expiry.
CREATE TABLE removed_user_tokens (
    hash       BYTEA       PRIMARY KEY CHECK (length(hash) = 32),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX removed_user_tokens_expires_idx ON removed_user_tokens (expires_at);

-- +goose Down

DROP TABLE removed_user_tokens;
ALTER TABLE devices DROP COLUMN access_unused;
ALTER TABLE device_refresh_tokens DROP COLUMN replaces;
