package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store/db"
)

// Account mutations follow one pattern, so that concurrent changes from the
// web server, the CLI and other users stay consistent:
//
//   - The caller passes an AccountRef: the account ID together with the
//     owner and version it read.
//   - The mutation runs in one transaction that locks the account row,
//     checks that the account still exists, is not removed and has the
//     expected owner (ErrNotFound otherwise, as for an unknown account) and
//     the expected version (ErrStale otherwise), applies all changes and
//     increments the version.
//
// Only deleting needs the sync lock in addition (see DeleteOrRemoveAccount):
// a sync writes only the OAuth token and refusal columns, never `version`
// (ReplaceOAuthToken, SetOAuthRefused, ClearOAuthRefused, each a
// compare-and-swap on the stored token), so every other change can happen
// while a sync runs and takes effect from the next one. UpdateAccount
// never writes the OAuth columns.

// ErrStale is returned when an account changed after the caller read it.
var ErrStale = errors.New("the account was changed meanwhile; reload and try again")

// AccountRef names the state of an account a mutation is based on.
type AccountRef struct {
	ID      int64
	OwnerID *int64 // nil for an account without owner
	Version int64
}

// Ref returns the reference to a's current state.
func (a *Account) Ref() AccountRef {
	return AccountRef{ID: a.ID, OwnerID: a.OwnerID, Version: a.Version}
}

// Connection is how to reach an account's server, with the password
// already encrypted for the account.
type Connection struct {
	Host        string
	Port        int
	TLSMode     TLSMode
	Username    string
	PasswordEnc []byte
}

// FolderFilters select the folders to archive.
type FolderFilters struct {
	Included []string // empty means all folders
	Excluded []string
}

// AccountChange lists the fields to change; nil fields keep their value.
type AccountChange struct {
	Name        *string
	Connection  *Connection
	PasswordEnc []byte // a new encrypted password; ignored with Connection
	Folders     *FolderFilters
	Enabled     *bool
	// SyncInterval sets the account's own sync interval; nil keeps it.
	SyncInterval *OwnInterval
	// SMTPAddresses replaces the addresses of an smtp account with this
	// complete list; ErrNotSMTP for other kinds. The audit entry of ctx gets
	// what was added and removed.
	SMTPAddresses *[]string
}

// OwnInterval is an account's own sync interval: D nil uses the server's,
// 0 keeps the account off the schedule.
type OwnInterval struct{ D *time.Duration }

// lockAccount locks the account row and checks it against ref.
func lockAccount(ctx context.Context, q *db.Queries, ref AccountRef) (db.Account, error) {
	r, err := q.LockAccount(ctx, ref.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if r.RemovedAt != nil || !sameOwner(r.OwnerID, ref.OwnerID) {
		return r, ErrNotFound
	}
	if r.Version != ref.Version {
		return r, ErrStale
	}
	return r, nil
}

func sameOwner(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// UpdateAccount applies all changes at once or none of them. It fails with
// ErrNotFound if the account is gone, removed or has another owner than in
// ref, with ErrStale if it changed after ref was read, and with ErrConflict
// if the owner already has an account with the new name.
func (s *Store) UpdateAccount(ctx context.Context, ref AccountRef, c AccountChange) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockAccount(ctx, q, ref)
		if err != nil {
			return err
		}
		switch kind := AccountKind(r.Kind); {
		case AccountAuth(r.Auth) == AuthOAuth2 && (c.Connection != nil || c.PasswordEnc != nil):
			return ErrOAuthAccount
		case !kind.HasServer() && (c.Connection != nil || c.PasswordEnc != nil || c.Folders != nil || c.SyncInterval != nil):
			return ErrNoServer
		case kind == KindImport && c.Enabled != nil:
			return ErrNoServer
		case kind != KindSMTP && c.SMTPAddresses != nil:
			return ErrNotSMTP
		}
		if c.SMTPAddresses != nil {
			added, removed, err := setSMTPAddresses(ctx, q, r.ID, *c.SMTPAddresses)
			if err != nil {
				return err
			}
			if e := auditFrom(ctx); e != nil {
				e.Detail("added", nonNil(added))
				e.Detail("removed", nonNil(removed))
			}
		}
		p := db.WriteAccountParams{
			ID: r.ID, Name: r.Name, Host: r.Host, Port: r.Port, TlsMode: r.TlsMode, Username: r.Username,
			PasswordEnc: r.PasswordEnc, IncludedFolders: r.IncludedFolders, ExcludedFolders: r.ExcludedFolders,
			Enabled: r.Enabled, SyncIntervalSeconds: r.SyncIntervalSeconds,
		}
		if c.Name != nil {
			p.Name = *c.Name
		}
		if c.Connection != nil {
			if c.Connection.Port < 1 || c.Connection.Port > 65535 {
				return fmt.Errorf("invalid port %d", c.Connection.Port)
			}
			p.Host, p.TlsMode, p.Username = c.Connection.Host, string(c.Connection.TLSMode), c.Connection.Username
			p.Port = int32(c.Connection.Port) //nolint:gosec // range checked above
			p.PasswordEnc = c.Connection.PasswordEnc
		} else if c.PasswordEnc != nil {
			p.PasswordEnc = c.PasswordEnc
		}
		if c.Folders != nil {
			p.IncludedFolders, p.ExcludedFolders = nonNil(c.Folders.Included), nonNil(c.Folders.Excluded)
		}
		if c.Enabled != nil {
			p.Enabled = *c.Enabled
		}
		if c.SyncInterval != nil {
			p.SyncIntervalSeconds = intervalToSeconds(c.SyncInterval.D)
		}
		err = q.WriteAccount(ctx, p)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("account %q: %w", p.Name, ErrConflict)
		}
		return err
	})
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// SetAccountOwner hands an account to another user, checked against ref
// like UpdateAccount. It fails with ErrConflict if that user already has an
// account with the same name. Removed accounts can be moved too, so their
// archived mail moves along. Shares stay, except one with the new owner.
//
// A new owner in another customer group (#470) is refused with
// ErrOtherGroup unless allowOtherGroup: then every share of the account
// ends, since all its readers are in the old group, and the pending entry
// gets from_group, to_group and shares_ended and is recorded under the new
// group. Both owners' rows, and the acting user's, stay locked FOR SHARE
// until the commit, in the users lock order (LockUserGroups). An
// auditor never owns accounts (ErrAuditorAccount). The account leaves
// every unrevoked auditor grant of the old owner (#393, decision 9): a
// grant left without accounts is revoked; the pending entry gets
// grants_changed.
func (s *Store) SetAccountOwner(ctx context.Context, ref AccountRef, owner int64, allowOtherGroup bool) error {
	err := s.inTx(ctx, func(q *db.Queries) error {
		r, err := q.LockAccount(ctx, ref.ID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !sameOwner(r.OwnerID, ref.OwnerID) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if r.Version != ref.Version {
			return ErrStale
		}
		ids := []int64{owner}
		if r.OwnerID != nil {
			ids = append(ids, *r.OwnerID)
		}
		// The acting user too, in the same statement and so in the users
		// lock order: dropAccountFromGrants locks it later for revoked_by,
		// and an admin who sorts before the owners would be taken after
		// them (pklnx/archivum#222).
		if by := actorID(ctx); by != nil {
			ids = append(ids, *by)
		}
		users, err := q.LockUserGroups(ctx, ids)
		if err != nil {
			return err
		}
		groups := map[int64]int64{}
		for _, u := range users {
			groups[u.ID] = u.GroupID
			if u.ID == owner && u.IsAuditor {
				return ErrAuditorAccount
			}
		}
		to, ok := groups[owner]
		if !ok {
			return fmt.Errorf("new owner: %w", ErrNotFound)
		}
		// A hold on the current owner, or on the owner's group (#470), would
		// no longer cover the account's mail once it belongs to someone else
		// in another group.
		if r.OwnerID != nil && *r.OwnerID != owner {
			holds, err := q.ActiveHoldsOnOwner(ctx, db.ActiveHoldsOnOwnerParams{
				AccountID: ref.ID, OwnerID: *r.OwnerID, GroupID: groups[*r.OwnerID], NewOwnerID: owner, NewGroupID: to,
			})
			if err != nil {
				return err
			}
			if len(holds) > 0 {
				return newHoldError(holds, "%v: the account's owner or their group is on legal hold %s")
			}
		}
		otherGroup := r.OwnerID != nil && groups[*r.OwnerID] != to
		if otherGroup && !allowOtherGroup {
			return ErrOtherGroup
		}
		if otherGroup {
			// #35: an account on its group's store, or whose store still
			// shares a row, cannot leave; the database checks it again at
			// commit (accounts_store_move).
			reason, err := q.AccountMoveBlocker(ctx, db.AccountMoveBlockerParams{AccountID: ref.ID, GroupID: to})
			if err != nil {
				return err
			}
			if reason != "" {
				return moveBlocked(&reason)
			}
		}
		var ended []string
		if otherGroup {
			if ended, err = q.DeleteAllAccountShares(ctx, ref.ID); err != nil {
				return err
			}
		}
		// Account, then users (both locked above), then grant rows.
		if r.OwnerID != nil && *r.OwnerID != owner {
			changed, err := dropAccountFromGrants(ctx, q, ref.ID, RevokeAccountMove)
			if err != nil {
				return err
			}
			if e := auditFrom(ctx); e != nil {
				e.Detail("grants_changed", changed)
			}
		}
		err = one(q.SetAccountOwner(ctx, db.SetAccountOwnerParams{ID: ref.ID, OwnerID: &owner}))
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("account name: %w", ErrConflict)
		}
		if err != nil {
			return err
		}
		// An account that changes group, or gets its first owner (from
		// "Without group"), counts elsewhere from now on: a snapshot moves
		// its bytes (requested last, after every row above).
		if r.OwnerID == nil || otherGroup {
			if err := requestUsageRefresh(ctx, q); err != nil {
				return err
			}
		}
		if otherGroup {
			if e := auditFrom(ctx); e != nil {
				from, err := q.GetGroupByID(ctx, groups[*r.OwnerID])
				if err != nil {
					return err
				}
				dest, err := q.GetGroupByID(ctx, to)
				if err != nil {
					return err
				}
				e.GroupID = &to
				e.Detail("from_group", map[string]any{"id": from.ID, "name": from.Name})
				e.Detail("to_group", map[string]any{"id": dest.ID, "name": dest.Name})
				e.Detail("shares_ended", nonNil(ended))
			}
		}
		// The new owner sees the account as their own; other shares stay,
		// and the old owner keeps no access unless shared (#389).
		if _, err = q.DeleteAccountShare(ctx, db.DeleteAccountShareParams{AccountID: ref.ID, UserID: owner}); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil {
			n, err := q.CountAccountShares(ctx, ref.ID)
			if err != nil {
				return err
			}
			e.Detail("shares_kept", n)
		}
		return nil
	})
	if err != nil {
		return moveRefused(err)
	}
	return nil
}

// RemoveResult tells how DeleteOrRemoveAccount handled an account.
type RemoveResult string

// Possible outcomes of DeleteOrRemoveAccount.
const (
	AccountDeleted RemoveResult = "deleted" // no archived mail: the account is gone
	AccountRemoved RemoveResult = "removed" // archived mail kept, credentials wiped
)

// DeleteOrRemoveAccount deletes an account without archived mail. An account
// with archived mail is marked as removed instead: its mail stays searchable
// and keeps showing where it came from, but the password is wiped and the
// account is never synced again. It is checked against ref like
// UpdateAccount. The caller must hold the account's sync lock on the connection of
// ctx, as RemoveAccountLocked does, so that no sync writes folders or
// messages for it meanwhile; a caller without it uses RemoveAccountLocked.
func (s *Store) DeleteOrRemoveAccount(ctx context.Context, ref AccountRef) (RemoveResult, error) {
	res, _, err := s.deleteOrRemoveAccount(ctx, ref)
	return res, err
}

// OAuthGrant is the grant of an OAuth account that removing or deleting
// it cleared, as stored at that moment: the caller revokes it at the
// provider once the removal is committed, unless InUse.
type OAuthGrant struct {
	AccountID int64
	Provider  string
	// TokenEnc is the sealed refresh token (archive.OpenOAuthToken).
	TokenEnc []byte
	// InUse: when the removal committed, another account of the archive
	// (of any user and customer group, not removed, with a stored token)
	// signed in to the same provider account. A revocation would end its
	// grant too, so the caller keeps the grant (pklnx/archivum#81).
	InUse bool
}

func (s *Store) deleteOrRemoveAccount(ctx context.Context, ref AccountRef) (RemoveResult, *OAuthGrant, error) {
	var (
		result RemoveResult
		grant  *OAuthGrant
	)
	err := s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockAccount(ctx, q, ref)
		if err != nil {
			return err
		}
		// Read under the row lock: a rotation meanwhile is not lost.
		grant = nil
		subject := ""
		if AccountAuth(r.Auth) == AuthOAuth2 && len(r.OauthTokenEnc) > 0 {
			grant = &OAuthGrant{AccountID: r.ID, Provider: deref(r.OauthProvider), TokenEnc: r.OauthTokenEnc}
			subject = deref(r.OauthSubject)
		}
		n, err := q.CountAccountLocations(ctx, ref.ID)
		if err != nil {
			return err
		}
		e := auditFrom(ctx)
		// A legal hold names the account: it stays, as a removed account,
		// so the hold's record keeps pointing at it.
		holds, err := q.HoldsNamingAccount(ctx, ref.ID)
		if err != nil {
			return err
		}
		if n > 0 || len(holds) > 0 {
			result = AccountRemoved
			if e != nil {
				e.Detail("result", string(result))
			}
			// A removed smtp account receives nothing; its addresses are
			// free for another account.
			if err := q.DeleteAccountSMTPAddresses(ctx, ref.ID); err != nil {
				return err
			}
			// A fill left running by a process that died keeps no password.
			if err := q.CancelAccountFills(ctx, ref.ID); err != nil {
				return err
			}
			if err := one(q.RemoveAccount(ctx, ref.ID)); err != nil {
				return err
			}
			return grantInUse(ctx, q, grant, subject, e)
		}
		result = AccountDeleted
		if e != nil {
			e.Detail("result", string(result))
		}
		if err := keepAccountGroup(ctx, q, ref.ID); err != nil {
			return err
		}
		// Auditor grants (#393) lose the account; one left without
		// accounts is revoked.
		if _, err := dropAccountFromGrants(ctx, q, ref.ID, RevokeAccountPurge); err != nil {
			return err
		}
		if err := q.DeleteAccountFolders(ctx, ref.ID); err != nil {
			return err
		}
		// An open switch of its content encryption ends with it (its job
		// may have failed and never come back to it).
		if _, err := q.EndContentCryptRun(ctx, db.EndContentCryptRunParams{AccountID: ref.ID, Outcome: "superseded"}); err != nil {
			return err
		}
		if err := one(q.DeleteAccount(ctx, ref.ID)); err != nil {
			return err
		}
		return grantInUse(ctx, q, grant, subject, e)
	})
	if err != nil {
		return result, nil, err
	}
	return result, grant, nil
}

// grantInUse sets grant.InUse, and records it in the removal's audit entry
// e, for a removal that cleared a grant (pklnx/archivum#81). It must be the
// last step of the removal's transaction, after the account's own row is
// removed or deleted, so that row no longer counts. The advisory lock on
// (provider, subject) serialises removals of accounts of the same provider
// account: a removal reads the others only once the earlier ones committed,
// so of two at the same time the later one sees the grant unused and
// revokes it. Holding the lock, the transaction runs only this read and
// the audit insert, which wait on nothing a removal holds.
func grantInUse(ctx context.Context, q *db.Queries, grant *OAuthGrant, subject string, e *AuditEntry) error {
	if grant == nil {
		return nil
	}
	if err := q.LockOAuthSubject(ctx, db.LockOAuthSubjectParams{
		Class: oauthSubjectLockClass, Provider: grant.Provider, Subject: subject,
	}); err != nil {
		return err
	}
	inUse, err := q.OAuthSubjectInUse(ctx, db.OAuthSubjectInUseParams{Provider: grant.Provider, Subject: subject})
	if err != nil {
		return err
	}
	grant.InUse = inUse
	if e != nil {
		e.Detail("oauth_grant_in_use", inUse)
	}
	return nil
}

// RemoveAccountLocked is DeleteOrRemoveAccount under the account's sync
// lock. It returns false, and changes nothing, while another session (a
// sync, fill, import or purge) holds the lock. The lock and the
// transaction share one dedicated connection (see locksession.go): with a
// separate lock connection, a delete would need two connections, and with
// every other one held by writers waiting for the blob lock it would wait
// for ever.
func (s *Store) RemoveAccountLocked(ctx context.Context, ref AccountRef) (RemoveResult, bool, error) {
	res, _, ok, err := s.RemoveAccountLockedGrant(ctx, ref)
	return res, ok, err
}

// RemoveAccountLockedGrant is RemoveAccountLocked that also returns the
// OAuth grant the removal cleared (nil for a password account or one
// without a stored token), for revoking it at the provider unless its
// InUse is set.
func (s *Store) RemoveAccountLockedGrant(ctx context.Context, ref AccountRef) (RemoveResult, *OAuthGrant, bool, error) {
	if ref.ID < 1 || ref.ID > math.MaxInt32 {
		return "", nil, false, fmt.Errorf("account id %d out of range for the sync lock", ref.ID)
	}
	l, err := s.newLockConn(ctx)
	if err != nil {
		return "", nil, false, err
	}
	defer l.Close(ctx)
	ok, err := l.tryLock(ctx, syncLockClass, int32(ref.ID)) //nolint:gosec // range checked above
	if err != nil || !ok {
		return "", nil, false, err
	}
	res, grant, err := s.deleteOrRemoveAccount(l.on(ctx), ref)
	if err != nil {
		return "", nil, true, err
	}
	return res, grant, true, nil
}

// ReplacePassword stores a new encryption of the same password, but only if
// the stored value is still old. It reports whether it replaced it.
func (s *Store) ReplacePassword(ctx context.Context, id int64, old, enc []byte) (bool, error) {
	n, err := s.q.ReplacePassword(ctx, db.ReplacePasswordParams{ID: id, OldEnc: old, NewEnc: enc})
	return n == 1, err
}
