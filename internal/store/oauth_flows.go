package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store/db"
)

// Sign-ins with Microsoft or Google in progress (pklnx/archivum#3, part
// 4), in oauth_flows. A flow belongs to the user who started it, expires
// after OAuthFlowTTL by the database's clock and is used once: by the
// reconnect or switch of its account, or by saving the new account. Its id
// is the SHA-256 of the state the browser carries, which is never stored;
// the PKCE verifier and, for a new account, the refresh token are sealed
// by the caller. No error here names a token, sealed or not.

// OAuthFlowTTL is how long a sign-in may take, from its start to saving
// the account; the table's check allows no more.
const OAuthFlowTTL = 10 * time.Minute

// The limits of open flows: per user, and in total.
const (
	MaxOAuthFlowsPerUser = 5
	MaxOAuthFlows        = 1000
)

// oauthFlowLockClass is the first key of the advisory lock that
// serialises the starts of flows ("mo" in ASCII); the second key is 0.
const oauthFlowLockClass = 0x6d6f

// oauthSubjectLockClass is the first key of the advisory lock that
// serialises the removals of accounts that sign in to the same provider
// account ("mu" in ASCII); the second key is a hash of provider and
// subject (pklnx/archivum#81).
const oauthSubjectLockClass = 0x6d75

// Flow errors.
var (
	// ErrOAuthFlowsPerUser and ErrOAuthFlowsTotal refuse a start over a
	// limit.
	ErrOAuthFlowsPerUser = errors.New("too many sign-ins in progress; finish or wait for one to expire")
	ErrOAuthFlowsTotal   = errors.New("too many sign-ins in progress on this server; try again in a few minutes")
	// ErrOAuthFlowGone: no such flow of the user, expired, or used.
	ErrOAuthFlowGone = errors.New("the sign-in expired or was already used; start it again")
	// ErrOAuthOtherMailbox refuses a reconnect or switch with the grant of
	// another mailbox than the account's.
	ErrOAuthOtherMailbox = errors.New("this sign-in belongs to another mailbox")
	// ErrOAuthSwitchServer refuses switching an account whose server is
	// not the provider's.
	ErrOAuthSwitchServer = errors.New("only an account on the provider's IMAP server can switch to its sign-in")
)

// OAuthFlow is a sign-in in progress.
type OAuthFlow struct {
	// ID is the SHA-256 of the state.
	ID     []byte
	UserID int64
	// AccountID is set for a reconnect or a switch.
	AccountID   *int64
	Provider    string
	VerifierEnc []byte
	// TokenEnc, Subject and Username are set once the sign-in of a new
	// account came back.
	TokenEnc          []byte
	Subject, Username string
	ExpiresAt         time.Time
}

// BeginOAuthFlow stores a new flow of f.UserID (ID, AccountID, Provider,
// VerifierEnc), expiring after OAuthFlowTTL. It first deletes the expired
// flows of all users, on their own: that delete stays when the start is
// refused, and the start holds no other user's flow when the new one locks
// its user. It then refuses with ErrOAuthFlowsPerUser or ErrOAuthFlowsTotal
// over a limit. Starts are serialised, so concurrent ones cannot exceed the
// limits.
func (s *Store) BeginOAuthFlow(ctx context.Context, f OAuthFlow) error {
	if len(f.ID) != 32 || len(f.VerifierEnc) == 0 {
		return errors.New("an OAuth flow needs its id and sealed verifier")
	}
	if err := s.q.DeleteExpiredOAuthFlows(ctx); err != nil {
		return err
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := q.LockOAuthFlows(ctx, oauthFlowLockClass); err != nil {
			return err
		}
		n, err := q.CountOpenOAuthFlows(ctx, f.UserID)
		if err != nil {
			return err
		}
		switch {
		case n.Mine >= MaxOAuthFlowsPerUser:
			return ErrOAuthFlowsPerUser
		case n.Total >= MaxOAuthFlows:
			return ErrOAuthFlowsTotal
		}
		return q.CreateOAuthFlow(ctx, db.CreateOAuthFlowParams{
			ID: f.ID, UserID: f.UserID, AccountID: f.AccountID, Provider: f.Provider, VerifierEnc: f.VerifierEnc,
		})
	})
}

// DeleteExpiredOAuthFlows deletes the sign-ins that expired unused, with
// their sealed verifier and token: hourly, and at each start of a flow.
func (s *Store) DeleteExpiredOAuthFlows(ctx context.Context) error {
	return s.q.DeleteExpiredOAuthFlows(ctx)
}

// GetOAuthFlow returns the flow with id of user, if it has not expired;
// ErrOAuthFlowGone otherwise, also for another user's flow.
func (s *Store) GetOAuthFlow(ctx context.Context, id []byte, user int64) (*OAuthFlow, error) {
	r, err := s.q.GetOAuthFlow(ctx, db.GetOAuthFlowParams{ID: id, UserID: user})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOAuthFlowGone
	}
	if err != nil {
		return nil, oauthStoreError(err)
	}
	return &OAuthFlow{
		ID: r.ID, UserID: r.UserID, AccountID: r.AccountID, Provider: r.Provider, VerifierEnc: r.VerifierEnc,
		TokenEnc: r.TokenEnc, Subject: deref(r.Subject), Username: deref(r.Username), ExpiresAt: r.ExpiresAt,
	}, nil
}

// SetOAuthFlowToken keeps the sealed token, subject and user name of a new
// account's sign-in in its flow, once: ErrOAuthFlowGone if the flow is
// gone, expired, of another user, of an account, or has its token already.
func (s *Store) SetOAuthFlowToken(ctx context.Context, id []byte, user int64, tokenEnc []byte, subject, username string) error {
	if len(tokenEnc) == 0 || subject == "" || username == "" {
		return errors.New("an OAuth flow's token needs a subject and a user name")
	}
	n, err := s.q.SetOAuthFlowToken(ctx, db.SetOAuthFlowTokenParams{
		ID: id, UserID: user, TokenEnc: tokenEnc, Subject: &subject, Username: &username,
	})
	if err != nil {
		return oauthStoreError(err)
	}
	if n != 1 {
		return ErrOAuthFlowGone
	}
	return nil
}

// OAuthReconnect is a new grant for an account, from a finished flow.
type OAuthReconnect struct {
	// FlowID and UserID name the flow, which is used up.
	FlowID []byte
	UserID int64
	// Provider and Subject are the grant's; TokenEnc is its refresh token,
	// sealed for the account.
	Provider, Subject string
	TokenEnc          []byte
	// Switch turns a password account into an OAuth account: its user
	// name must equal Email (without case), a verified address of the
	// grant, and its host Host, the provider's IMAP server; Host, Port and
	// TLSMode are stored. Without Switch it is a reconnect: the account's
	// provider and subject must be the grant's.
	Switch  bool
	Email   string
	Host    string
	Port    int
	TLSMode TLSMode
}

// ReconnectOAuth stores a new grant for the account of ref, owned by
// rc.UserID, and uses up the flow, in one transaction: a reconnect
// replaces the token of an OAuth account of the same mailbox; a switch
// turns a password account of the same mailbox into an OAuth account and
// empties its password. Either ends a refusal and changes the version;
// the audit entry of ctx gets the field "oauth". ErrNotFound and ErrStale
// as for UpdateAccount, ErrOAuthFlowGone without the flow,
// ErrOAuthOtherMailbox for another mailbox, ErrOAuthSwitchServer for a
// switch of an account on another server; nothing changes then and the
// flow stays.
func (s *Store) ReconnectOAuth(ctx context.Context, ref AccountRef, rc OAuthReconnect) error {
	if len(rc.TokenEnc) == 0 || rc.Subject == "" || rc.Provider == "" {
		return errors.New("a reconnect needs the grant's provider, subject and token")
	}
	if ref.OwnerID == nil || *ref.OwnerID != rc.UserID {
		return ErrNotFound
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockAccount(ctx, q, ref)
		if err != nil {
			return err
		}
		if _, err := q.TakeOAuthFlowForAccount(ctx, db.TakeOAuthFlowForAccountParams{ID: rc.FlowID, UserID: rc.UserID, AccountID: &r.ID}); errors.Is(err, pgx.ErrNoRows) {
			return ErrOAuthFlowGone
		} else if err != nil {
			return oauthStoreError(err)
		}
		if rc.Switch {
			switch {
			case AccountAuth(r.Auth) != AuthPassword || AccountKind(r.Kind) != KindIMAP:
				return ErrStale
			case !strings.EqualFold(strings.TrimSuffix(r.Host, "."), rc.Host):
				return ErrOAuthSwitchServer
			case rc.Email == "" || !strings.EqualFold(strings.TrimSpace(r.Username), rc.Email):
				return ErrOAuthOtherMailbox
			case rc.Port < 1 || rc.Port > 65535:
				return errors.New("invalid port")
			}
			err = q.SwitchToOAuth(ctx, db.SwitchToOAuthParams{
				ID: r.ID, OauthProvider: &rc.Provider, OauthSubject: &rc.Subject, TokenEnc: rc.TokenEnc,
				Host: rc.Host, Port: int32(rc.Port), TlsMode: string(rc.TLSMode), //nolint:gosec // range checked above
			})
		} else {
			if AccountAuth(r.Auth) != AuthOAuth2 {
				return ErrStale
			}
			if deref(r.OauthProvider) != rc.Provider || deref(r.OauthSubject) != rc.Subject {
				return ErrOAuthOtherMailbox
			}
			err = q.ReconnectOAuthAccount(ctx, db.ReconnectOAuthAccountParams{ID: r.ID, TokenEnc: rc.TokenEnc})
		}
		if err != nil {
			return oauthStoreError(err)
		}
		if e := auditFrom(ctx); e != nil {
			e.Detail("fields", []string{"oauth"})
			e.Detail("provider", rc.Provider)
			if rc.Switch {
				e.Detail("auth", map[string]any{"from": string(AuthPassword), "to": string(AuthOAuth2)})
			}
		}
		return nil
	})
}

// CreateAccountFromOAuthFlow saves a new OAuth account a from the finished
// flow flowID of user, in one transaction: it uses up the flow, which must
// still hold flowTokenEnc (the token the caller opened and checked), and
// creates the account with the refresh token that seal returns, sealed for
// the new ID. ErrOAuthFlowGone without such a flow; otherwise as
// CreateAccountSealed.
func (s *Store) CreateAccountFromOAuthFlow(ctx context.Context, a *Account, flowID []byte, user int64, flowTokenEnc []byte,
	seal func(id int64) ([]byte, error)) error {
	if !a.IsOAuth() || len(flowTokenEnc) == 0 {
		return errors.New("an account from an OAuth flow signs in with OAuth")
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		// The user before the flow, as DeleteUser takes them; FOR SHARE, as
		// the new account's insert locks its owner.
		if _, err := q.LockUserGroups(ctx, []int64{user}); err != nil {
			return err
		}
		if _, err := q.TakeOAuthFlowWithToken(ctx, db.TakeOAuthFlowWithTokenParams{ID: flowID, UserID: user, TokenEnc: flowTokenEnc}); errors.Is(err, pgx.ErrNoRows) {
			return ErrOAuthFlowGone
		} else if err != nil {
			return oauthStoreError(err)
		}
		return createSealed(ctx, q, a, seal)
	})
}
