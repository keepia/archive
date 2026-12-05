-- +goose Up

-- Alert mail follow-ups (keepia/archive#13, keepia/archive#15).
--
-- storage_states.mailed_state is the state the last mail of a storage
-- scope announced, as mailed_state is for syncs and fills (00045); NULL
-- while no mail of the scope was ever enqueued. A scope is mailed only
-- when its state differs from it, so a change and its reversal between
-- two mail passes send nothing (#13). mailed_seq stays: it records that
-- an earlier mail exists, which a scope back at ok needs.
--
-- user_notify_emails gets a pending address beside the active one (#15):
-- notify_email is only the active address (confirmed, or unconfirmed
-- after a 5.1.x bounce), notify_email_pending the new address that waits
-- for its code, with the UI's language when it was asked for. The code
-- columns belong to the pending address. The active address keeps getting
-- alert mail until the pending one is confirmed, which swaps them.
--
-- Both tables hold one row per admin or per storage scope; the new
-- columns have no default and cause no rewrite, and the CHECKs scan these
-- few rows.
ALTER TABLE storage_states
    ADD COLUMN mailed_state TEXT CHECK (mailed_state IN ('ok', 'warn', 'full', 'overflow', 'disk_low'));
-- The last mail said the current state only where it covered the last
-- transition. A row with 0 < mailed_seq < event_seq keeps NULL and is due
-- as before the upgrade; a row never mailed stays due only when not ok.
UPDATE storage_states SET mailed_state = state WHERE mailed_seq > 0 AND mailed_seq = event_seq;

ALTER TABLE user_notify_emails
    ADD COLUMN notify_email_pending TEXT
        CHECK (char_length(notify_email_pending) BETWEEN 3 AND 254 AND notify_email_pending !~ '[[:cntrl:]]'),
    ADD COLUMN notify_email_pending_language TEXT CHECK (notify_email_pending_language IN ('de', 'en'));
-- An address set but not yet confirmed (and not bounced) waits for its
-- code: it becomes the pending address, with its code. Confirmed and
-- bounced addresses stay active.
UPDATE user_notify_emails
SET notify_email_pending = notify_email, notify_email_pending_language = notify_email_language,
    notify_email = NULL, notify_email_language = NULL
WHERE notify_email IS NOT NULL AND notify_email_confirmed_at IS NULL AND notify_email_bounced_at IS NULL;
-- After the backfill: every address waiting for its code has a code hash,
-- so this CHECK fails on such a row before it.
ALTER TABLE user_notify_emails ADD CONSTRAINT user_notify_emails_code_pending_check
    CHECK (notify_email_pending IS NOT NULL OR notify_email_code_hash IS NULL);

-- +goose Down

-- The old model has one address. A confirmed address stays and loses the
-- pending one and its code. Otherwise (no active address, or a bounced
-- one) the pending address takes its place, unconfirmed, with its code,
-- as setting it did before.
UPDATE user_notify_emails
SET notify_email_code_hash = NULL, notify_email_code_expires_at = NULL, notify_email_code_attempts = 0
WHERE notify_email_pending IS NOT NULL AND notify_email_confirmed_at IS NOT NULL;
UPDATE user_notify_emails
SET notify_email = notify_email_pending, notify_email_language = notify_email_pending_language, notify_email_bounced_at = NULL
WHERE notify_email_pending IS NOT NULL AND notify_email_confirmed_at IS NULL;
ALTER TABLE user_notify_emails DROP CONSTRAINT user_notify_emails_code_pending_check;
ALTER TABLE user_notify_emails DROP COLUMN notify_email_pending, DROP COLUMN notify_email_pending_language;
ALTER TABLE storage_states DROP COLUMN mailed_state;
