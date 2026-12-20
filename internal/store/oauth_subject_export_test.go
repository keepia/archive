package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store/db"
)

// OAuthSubjectLockClassForTest is the first key of the lock that
// serialises the removals of accounts of one provider account.
const OAuthSubjectLockClassForTest = oauthSubjectLockClass

// LockOAuthSubjectInTxForTest takes that lock in tx, as a removal does, so
// that the test decides when it is released.
func LockOAuthSubjectInTxForTest(ctx context.Context, tx pgx.Tx, provider, subject string) error {
	return db.New(tx).LockOAuthSubject(ctx, db.LockOAuthSubjectParams{
		Class: oauthSubjectLockClass, Provider: provider, Subject: subject,
	})
}
