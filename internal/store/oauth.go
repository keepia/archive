package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/keepia/archive/internal/store/db"
)

// The OAuth columns of an account (keepia/archive#3, part 3) change only
// here, each by a compare-and-swap on the sealed token as stored, and
// never change the account's version: a rotation or a refusal found by a
// sync must not make an open edit stale. UpdateAccount never writes them.
// Their errors carry no token, sealed or not: oauthStoreError keeps only
// the database's error code and constraint.

// OAuthState is an OAuth account's grant as stored now.
type OAuthState struct {
	Provider string
	// TokenEnc is the sealed refresh token; nil for a removed account.
	TokenEnc []byte
	// RefusedAt is set while the grant is flagged as refused.
	RefusedAt *time.Time
}

// OAuthToken returns the grant of an OAuth account as stored now, read
// right before each refresh. ErrNotFound if the account does not exist,
// ErrNotOAuth for a password account.
func (s *Store) OAuthToken(ctx context.Context, id int64) (OAuthState, error) {
	r, err := s.q.GetOAuthToken(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return OAuthState{}, ErrNotFound
	}
	if err != nil {
		return OAuthState{}, oauthStoreError(err)
	}
	if AccountAuth(r.Auth) != AuthOAuth2 {
		return OAuthState{}, ErrNotOAuth
	}
	st := OAuthState{Provider: deref(r.OauthProvider), RefusedAt: r.OauthRefusedAt}
	if r.RemovedAt == nil {
		st.TokenEnc = r.OauthTokenEnc
	}
	return st, nil
}

// ErrNotOAuth is returned for an OAuth operation on a password account.
var ErrNotOAuth = errors.New("the account does not sign in with OAuth")

// ReplaceOAuthToken stores enc, a rotated refresh token, if the stored one
// is still old, and ends a refusal. It reports whether it replaced it. A
// removed account keeps no token. The version stays.
func (s *Store) ReplaceOAuthToken(ctx context.Context, id int64, old, enc []byte) (bool, error) {
	if len(old) == 0 || len(enc) == 0 {
		return false, errors.New("replace the OAuth token: empty token")
	}
	n, err := s.q.ReplaceOAuthToken(ctx, db.ReplaceOAuthTokenParams{ID: id, OldEnc: old, NewEnc: enc})
	return n == 1, oauthStoreError(err)
}

// SetOAuthRefused flags the account's grant as refused by the provider,
// if the stored token is still enc, the one that was refused; an earlier
// flag keeps its time. It reports whether the stored token was enc. A sync
// that read the token before a reconnect replaced it flags nothing.
func (s *Store) SetOAuthRefused(ctx context.Context, id int64, enc []byte) (bool, error) {
	if len(enc) == 0 {
		return false, nil
	}
	n, err := s.q.SetOAuthRefused(ctx, db.SetOAuthRefusedParams{ID: id, TokenEnc: enc})
	return n == 1, oauthStoreError(err)
}

// ClearOAuthRefused ends a refusal after a successful refresh with enc, if
// enc is still the stored token. It reports whether a flag was cleared.
func (s *Store) ClearOAuthRefused(ctx context.Context, id int64, enc []byte) (bool, error) {
	if len(enc) == 0 {
		return false, nil
	}
	n, err := s.q.ClearOAuthRefused(ctx, db.ClearOAuthRefusedParams{ID: id, TokenEnc: enc})
	return n == 1, oauthStoreError(err)
}

// oauthStoreError keeps of a database error only its code and constraint:
// the detail of a constraint violation lists the row, sealed token
// included.
func oauthStoreError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		if pgErr.ConstraintName != "" {
			return fmt.Errorf("store the OAuth token: database error %s (constraint %s)", pgErr.Code, pgErr.ConstraintName)
		}
		return fmt.Errorf("store the OAuth token: database error %s", pgErr.Code)
	}
	return err
}
