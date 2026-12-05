package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestOAuthStoreErrorKeepsNoRow: an error of the OAuth columns' queries
// keeps the database's code and constraint, never the message, detail or
// where of the database error, which can list the row with its sealed
// token.
func TestOAuthStoreErrorKeepsNoRow(t *testing.T) {
	const marker = "row-SECRET-value"
	pgErr := &pgconn.PgError{
		Code: "23514", ConstraintName: "accounts_oauth_password_check",
		Message: "violates " + marker, Detail: "Failing row contains (" + marker + ")", Where: marker,
	}
	got := oauthStoreError(fmt.Errorf("wrapped: %w", pgErr))
	if strings.Contains(got.Error(), marker) || !strings.Contains(got.Error(), "23514") || !strings.Contains(got.Error(), "accounts_oauth_password_check") {
		t.Fatalf("error: %q", got)
	}
	if got := oauthStoreError(&pgconn.PgError{Code: "40001", Message: marker}); strings.Contains(got.Error(), marker) {
		t.Fatalf("error without constraint: %q", got)
	}
	if !errors.Is(oauthStoreError(context.Canceled), context.Canceled) || oauthStoreError(nil) != nil {
		t.Fatal("other errors are kept as they are")
	}
}
