-- Sign-ins with Microsoft or Google in progress (pklnx/archivum#3, part 4).
-- The id is the SHA-256 of the state the browser carries; a flow expires
-- after 10 minutes by the database's clock.

-- name: LockOAuthFlows :exec
-- Serialises the starts of flows, so the limits per user and in total hold.
SELECT pg_advisory_xact_lock(@class::int, 0);

-- name: DeleteExpiredOAuthFlows :exec
-- Waits for no flow: two deletes could otherwise meet the same rows in
-- different orders. A locked row goes with the next delete.
DELETE FROM oauth_flows WHERE id IN (
    SELECT id FROM oauth_flows WHERE expires_at <= now() FOR UPDATE SKIP LOCKED);

-- name: CountOpenOAuthFlows :one
SELECT count(*) FILTER (WHERE user_id = @user_id) AS mine, count(*) AS total
FROM oauth_flows WHERE expires_at > now();

-- name: CreateOAuthFlow :exec
INSERT INTO oauth_flows (id, user_id, account_id, provider, verifier_enc, created_at, expires_at)
VALUES (@id, @user_id, @account_id, @provider, @verifier_enc, now(), now() + interval '10 minutes');

-- name: GetOAuthFlow :one
-- A flow of the user that has not expired.
SELECT * FROM oauth_flows WHERE id = @id AND user_id = @user_id AND expires_at > now();

-- name: SetOAuthFlowToken :execrows
-- The sign-in of a new account came back: its sealed token waits here
-- until the account is saved. Once only.
UPDATE oauth_flows SET token_enc = @token_enc, subject = @subject, username = @username
WHERE id = @id AND user_id = @user_id AND account_id IS NULL AND token_enc IS NULL AND expires_at > now();

-- name: TakeOAuthFlowForAccount :one
-- Uses up the flow of a reconnect or switch of the account, before its
-- token was stored.
DELETE FROM oauth_flows
WHERE id = @id AND user_id = @user_id AND account_id = @account_id AND token_enc IS NULL AND expires_at > now()
RETURNING id;

-- name: TakeOAuthFlowWithToken :one
-- Uses up the flow of a new account, if it still holds the token read.
DELETE FROM oauth_flows
WHERE id = @id AND user_id = @user_id AND account_id IS NULL AND token_enc = @token_enc AND expires_at > now()
RETURNING id;

-- name: ReconnectOAuthAccount :exec
-- A new grant of the same mailbox: the token replaces the stored one and
-- ends a refusal; the version changes (a user's act).
UPDATE accounts SET oauth_token_enc = @token_enc, oauth_refused_at = NULL, version = version + 1, updated_at = now()
WHERE id = @id AND auth = 'oauth2';

-- name: SwitchToOAuth :exec
-- A password account turns into an OAuth account of the same mailbox: the
-- provider's server, no password.
UPDATE accounts
SET auth = 'oauth2', oauth_provider = @oauth_provider, oauth_subject = @oauth_subject, oauth_token_enc = @token_enc,
    oauth_refused_at = NULL, password_enc = ''::bytea, host = @host, port = @port, tls_mode = @tls_mode,
    version = version + 1, updated_at = now()
WHERE id = @id AND auth = 'password' AND kind = 'imap';
