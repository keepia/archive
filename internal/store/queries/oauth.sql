-- name: LockOAuthSubject :exec
-- Serialises the removals of accounts that sign in to the same provider
-- account (pklnx/archivum#81), until the transaction ends.
SELECT pg_advisory_xact_lock(@class::int, hashtext(@provider::text || ':' || @subject::text));

-- name: OAuthSubjectInUse :one
-- Whether an account keeps a grant of the provider account: not removed,
-- with a stored token. Accounts of every user and customer group count,
-- disabled ones and ones waiting for a reconnect too. Run after the
-- removal itself, so the removed account no longer matches.
SELECT EXISTS (
    SELECT 1 FROM accounts
    WHERE auth = 'oauth2' AND oauth_provider = @provider::text AND oauth_subject = @subject::text
      AND removed_at IS NULL AND oauth_token_enc IS NOT NULL
) AS in_use;
