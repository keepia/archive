package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store/db"
)

// Customer groups (#470). One shared instance serves several customers:
// every user belongs to exactly one group, and an account to its owner's
// group. Shares stay inside a group (ShareAccount, the triggers of 00034
// and the read side in ListScopeAccounts), and every audit entry records
// its group (AuditClass). The operator, the instance admin, manages the
// groups.

// ErrGroupRequired is returned when a user is created without a group
// while several groups exist.
var ErrGroupRequired = errors.New("choose a group")

// ErrUnknownGroup is returned for a group that does not exist.
var ErrUnknownGroup = errors.New("unknown group")

// ErrGroupInUse is returned when a group that still has users would be
// removed.
var ErrGroupInUse = errors.New("the group still has users")

// ErrGroupHeld is returned when a group that a legal hold names, active or
// released, would be removed (#470): holds are a record and keep what they
// name. errors.Is matches it to ErrGroupInUse too.
var ErrGroupHeld error = groupHeldError{}

type groupHeldError struct{}

func (groupHeldError) Error() string { return "a legal hold names the group" }

// Is makes ErrGroupHeld match ErrGroupInUse.
func (groupHeldError) Is(target error) bool { return target == ErrGroupInUse }

// ErrLastGroup is returned when the only group would be removed: every
// user needs one.
var ErrLastGroup = errors.New("the last group cannot be removed")

// ErrInvalidGroupName is returned for an empty, too long or otherwise
// unusable group name.
var ErrInvalidGroupName = errors.New("a group name has 1 to 100 characters, without control characters or spaces at either end")

// ErrShareOtherGroup is returned when an account would be shared with a
// user of another group. The web layer answers it like an unknown user.
var ErrShareOtherGroup = errors.New("the user is not in the account's group")

// ErrOtherGroup is returned when an account would move to an owner of
// another group without allowOtherGroup.
var ErrOtherGroup = errors.New("the new owner is in another group")

// ErrGroupSettingFixed is returned when the deduplication setting of a
// group would change after an account entered it (#35).
var ErrGroupSettingFixed = errors.New("the group's deduplication setting is fixed: an account has entered the group")

// ErrGroupWaiting is returned when the setting of a group that had
// accounts before message stores existed would change the way a new
// group's does: it waits for the operator's choice (#35, part 3).
var ErrGroupWaiting = errors.New("the group waits for its deduplication choice")

// ErrSeparateStorage is returned when an account would leave its group
// while it writes into the group's message store (#35): its storage is
// separated first (part 3).
var ErrSeparateStorage = errors.New("the account uses its group's message store; separate the account's storage first")

// ErrStorageShared is returned when an account would leave its group
// while its message store shares a row with another store (#35): the
// storage split (part 3) gives each store its own first.
var ErrStorageShared = errors.New("the account's messages are still shared with another store; wait for the storage split")

// Group is a customer group.
type Group struct {
	ID        int64
	Name      string
	CreatedAt time.Time
	// Deduplicate is the group's deduplication setting (#35): whether its
	// accounts share one message store. Nil while the group waits for the
	// operator's choice (it had accounts before message stores; it then
	// deduplicates inside the group, as before).
	Deduplicate *bool
	// DeduplicateFixedAt is when the setting was fixed: at the first
	// account that entered the group, or the choice of a waiting group.
	// Nil while it can still change.
	DeduplicateFixedAt *time.Time
	// EncryptionDefault: new accounts of the group's users start with
	// their content encryption on (#22, part 3b). EncryptionLocked:
	// switching an account of the group off is refused. NoOfflineCopies:
	// devices keep no copy of the group's encrypted accounts (OfflineScope,
	// pklnx/archivum#247).
	EncryptionDefault, EncryptionLocked, NoOfflineCopies bool
	// Users and Accounts are counted by ListGroups only; Accounts includes
	// removed ones.
	Users, Accounts int64
}

// Waiting reports whether the group waits for its deduplication choice.
func (g *Group) Waiting() bool { return g.Deduplicate == nil }

func groupFromDB(r db.CustomerGroup) *Group {
	return &Group{ID: r.ID, Name: r.Name, CreatedAt: r.CreatedAt, Deduplicate: r.Deduplicate, DeduplicateFixedAt: r.DeduplicateFixedAt,
		EncryptionDefault: r.EncryptionDefault, EncryptionLocked: r.EncryptionLocked, NoOfflineCopies: r.NoOfflineCopies}
}

// ValidateGroupName checks a group name, which must already be trimmed.
func ValidateGroupName(name string) error {
	n := utf8.RuneCountInString(name)
	if n < 1 || n > 100 || name != strings.TrimSpace(name) || !utf8.ValidString(name) ||
		strings.ContainsFunc(name, unicode.IsControl) {
		return ErrInvalidGroupName
	}
	return nil
}

// auditGroup records a group action's group in the pending entry.
func auditGroup(ctx context.Context, g db.CustomerGroup) {
	if e := auditFrom(ctx); e != nil {
		id := g.ID
		e.GroupID = &id
		e.Detail("group_id", g.ID)
		e.Detail("group", g.Name)
	}
}

// keepAccountGroup records the group of an account that the transaction
// deletes in the pending entry, which is written after the row is gone.
func keepAccountGroup(ctx context.Context, q *db.Queries, accountID int64) error {
	e := auditFrom(ctx)
	if e == nil || e.GroupID != nil || e.class != AuditTargeted {
		return nil
	}
	g, err := q.AccountGroupID(ctx, accountID)
	if err != nil && !isNoRows(err) {
		return err
	}
	e.GroupID = g
	return nil
}

// CreateGroup adds a group that does not deduplicate (CreateGroupWith).
func (s *Store) CreateGroup(ctx context.Context, name string) (*Group, error) {
	return s.CreateGroupWith(ctx, name, false)
}

// CreateGroupWith adds a group with its deduplication setting (#35): with
// deduplicate, the group's accounts write into one message store of the
// group (and the store is created with it); without, each account has its
// own. The setting can change until the first account enters the group
// (SetGroupDeduplicate). A name that exists already, regardless of case,
// is ErrConflict. The pending entry (group.add) records the setting.
func (s *Store) CreateGroupWith(ctx context.Context, name string, deduplicate bool) (*Group, error) {
	if err := ValidateGroupName(name); err != nil {
		return nil, err
	}
	var g *Group
	err := s.inTx(ctx, func(q *db.Queries) error {
		r, err := q.InsertGroup(ctx, db.InsertGroupParams{Name: name, Deduplicate: deduplicate})
		if isUniqueViolation(err) {
			return fmt.Errorf("group %q: %w", name, ErrConflict)
		}
		if err != nil {
			return err
		}
		auditGroup(ctx, r)
		if e := auditFrom(ctx); e != nil {
			e.Detail("deduplicate", deduplicate)
		}
		g = groupFromDB(r)
		return nil
	})
	return g, err
}

// SetGroupDeduplicate changes the deduplication setting of a group before
// its first account (#35). ErrGroupSettingFixed once an account has
// entered the group (also after all accounts left; the database refuses
// it too), ErrGroupWaiting for a group that waits for its choice,
// ErrUnknownGroup for an unknown id. changed is false when the setting
// already was deduplicate (no entry is written then). The pending entry
// (group.deduplicate) gets the old and the new setting.
func (s *Store) SetGroupDeduplicate(ctx context.Context, id int64, deduplicate bool) (changed bool, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		changed = false
		g, err := q.LockGroup(ctx, id)
		if isNoRows(err) {
			return ErrUnknownGroup
		}
		if err != nil {
			return err
		}
		auditGroup(ctx, g)
		switch {
		case g.Deduplicate == nil:
			return ErrGroupWaiting
		case *g.Deduplicate == deduplicate:
			skipAudit(ctx)
			return nil
		case g.DeduplicateFixedAt != nil:
			return ErrGroupSettingFixed
		}
		if err := one(q.SetGroupDeduplicate(ctx, db.SetGroupDeduplicateParams{ID: id, Deduplicate: deduplicate})); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil {
			e.Detail("from", *g.Deduplicate)
			e.Detail("deduplicate", deduplicate)
		}
		changed = true
		return nil
	})
	if isPgCode(err, "KA003") {
		return false, ErrGroupSettingFixed
	}
	return changed, err
}

// moveBlocked maps the reason of account_move_blocker (migration 00048)
// to its error; nil for none.
func moveBlocked(reason *string) error {
	if reason == nil {
		return nil
	}
	switch *reason {
	case "separate":
		return ErrSeparateStorage
	case "split":
		return ErrStorageShared
	}
	return fmt.Errorf("the account cannot leave its group: %s", *reason)
}

// moveRefused maps the refusal of the move triggers (SQLSTATE KA002, the
// reason in the hint) to its error.
func moveRefused(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "KA002" {
		hint := pgErr.Hint
		return moveBlocked(&hint)
	}
	return err
}

// isPgCode reports whether err is a PostgreSQL error with the SQLSTATE.
func isPgCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// RenameGroup renames a group. ErrConflict if another group has that
// name, ErrUnknownGroup for an unknown id.
func (s *Store) RenameGroup(ctx context.Context, id int64, name string) error {
	if err := ValidateGroupName(name); err != nil {
		return err
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		old, err := q.LockGroup(ctx, id)
		if isNoRows(err) {
			return ErrUnknownGroup
		}
		if err != nil {
			return err
		}
		_, err = q.RenameGroup(ctx, db.RenameGroupParams{ID: id, Name: name})
		if isUniqueViolation(err) {
			return fmt.Errorf("group %q: %w", name, ErrConflict)
		}
		if err != nil {
			return err
		}
		auditGroup(ctx, db.CustomerGroup{ID: id, Name: name})
		if e := auditFrom(ctx); e != nil {
			e.Detail("from", old.Name)
		}
		return nil
	})
}

// DeleteGroup removes a group without users. ErrGroupInUse while it has
// users, ErrGroupHeld (also ErrGroupInUse) while a legal hold names it,
// ErrLastGroup for the only group, ErrUnknownGroup for an unknown id.
func (s *Store) DeleteGroup(ctx context.Context, id int64) error {
	err := s.inTx(ctx, func(q *db.Queries) error {
		g, err := q.LockGroup(ctx, id)
		if isNoRows(err) {
			return ErrUnknownGroup
		}
		if err != nil {
			return err
		}
		if n, err := q.CountGroups(ctx); err != nil {
			return err
		} else if n <= 1 {
			return ErrLastGroup
		}
		if n, err := q.CountGroupUsers(ctx, id); err != nil {
			return err
		} else if n > 0 {
			return ErrGroupInUse
		}
		auditGroup(ctx, g)
		return one(q.DeleteGroup(ctx, id))
	})
	// A legal hold naming the group (released ones too), or a user added
	// concurrently: the foreign key refuses the delete (restrict_violation
	// on PostgreSQL 18, foreign_key_violation before).
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "23001" || pgErr.Code == "23503") {
		if pgErr.ConstraintName == "legal_holds_group_id_fkey" {
			return ErrGroupHeld
		}
		return ErrGroupInUse
	}
	return err
}

// ListGroups returns every group with its user and account counts, by
// name.
func (s *Store) ListGroups(ctx context.Context) ([]Group, error) {
	rows, err := s.q.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Group, 0, len(rows))
	for _, r := range rows {
		out = append(out, Group{ID: r.ID, Name: r.Name, CreatedAt: r.CreatedAt, Users: r.Users, Accounts: r.Accounts,
			Deduplicate: r.Deduplicate, DeduplicateFixedAt: r.DeduplicateFixedAt,
			EncryptionDefault: r.EncryptionDefault, EncryptionLocked: r.EncryptionLocked, NoOfflineCopies: r.NoOfflineCopies})
	}
	return out, nil
}

// GetGroup looks up a group by id; ErrUnknownGroup if there is none.
func (s *Store) GetGroup(ctx context.Context, id int64) (*Group, error) {
	r, err := s.q.GetGroupByID(ctx, id)
	if isNoRows(err) {
		return nil, ErrUnknownGroup
	}
	if err != nil {
		return nil, err
	}
	return groupFromDB(r), nil
}

// GetGroupByName looks up a group by name, regardless of case;
// ErrUnknownGroup if there is none.
func (s *Store) GetGroupByName(ctx context.Context, name string) (*Group, error) {
	r, err := s.q.GetGroupByName(ctx, strings.TrimSpace(name))
	if isNoRows(err) {
		return nil, ErrUnknownGroup
	}
	if err != nil {
		return nil, err
	}
	return groupFromDB(r), nil
}

// EndedShare is a share a group change ended.
type EndedShare struct {
	Account string `json:"account"`
	Owner   string `json:"owner"`
	User    string `json:"user"`
}

// GroupChange is what SetUserGroup did.
type GroupChange struct {
	// Changed is false when the user already was in the group: nothing
	// happened and no entry was written.
	Changed  bool
	From, To string
	Ended    []EndedShare
	// GrantsRevoked are the auditor grants (#393) that the change revoked
	// because they would cross groups.
	GrantsRevoked []RevokedGrant
}

// SetUserGroup moves a user into another group. In the same transaction it
// ends every share that would then cross groups: the user's accounts
// shared with users of the old group and old-group accounts shared with
// the user. It also revokes every unrevoked auditor grant (#393) of the
// user, as auditor or as owner, that would cross groups, and ends the
// sessions bound to them (all sessions of a moved auditor), with one
// auditor.revoke entry per grant in the old group. The pending entry
// (user.group_change) gets from_group, to_group, shares_ended and
// grants_revoked, and is recorded under the new group.
//
// An active legal hold that names the old group and covers an account the
// user owns refuses the change with a HoldError (#470, part 4): in the new
// group, the hold would no longer cover that mail.
func (s *Store) SetUserGroup(ctx context.Context, userID, groupID int64) (GroupChange, error) {
	var c GroupChange
	err := s.inTx(ctx, func(q *db.Queries) error {
		// The user FOR UPDATE and the acting admin FOR KEY SHARE (revoked_by
		// of the grants revoked below references them) in the users lock
		// order, before any grant row (pklnx/archivum#208): keepAnAdmin
		// holds the unlocked admins while it waits for a user's row.
		if err := lockOwnerAndActor(ctx, q, userID, actorID(ctx)); err != nil {
			return err
		}
		u, err := lockUser(ctx, q, userID) // held already: reads the row
		if err != nil {
			return err
		}
		from, err := q.GetGroupByID(ctx, u.GroupID)
		if err != nil {
			return err
		}
		to, err := q.GetGroupByID(ctx, groupID)
		if isNoRows(err) {
			return ErrUnknownGroup
		}
		if err != nil {
			return err
		}
		c = GroupChange{From: from.Name, To: to.Name, Ended: []EndedShare{}, GrantsRevoked: []RevokedGrant{}}
		if u.GroupID == groupID {
			skipAudit(ctx)
			return nil
		}
		holds, err := q.ActiveGroupHoldsOnUser(ctx, db.ActiveGroupHoldsOnUserParams{GroupID: u.GroupID, OwnerID: userID})
		if err != nil {
			return err
		}
		if len(holds) > 0 {
			return newHoldError(holds, "%v: the user's accounts are held through their group by legal hold %s")
		}
		// An account that writes into the group's store, or whose store
		// still shares a row, cannot leave (#35); the database checks it
		// again at commit (users_store_move).
		blocked, err := q.UserMoveBlocker(ctx, db.UserMoveBlockerParams{UserID: userID, GroupID: groupID})
		if err == nil {
			return fmt.Errorf("account %s: %w", blocked.Name, moveBlocked(&blocked.Reason))
		}
		if !isNoRows(err) {
			return err
		}
		_, err = q.SetUserGroup(ctx, db.SetUserGroupParams{ID: userID, GroupID: groupID})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" { // removed concurrently
			return ErrUnknownGroup
		}
		if err != nil {
			return err
		}
		// The user's row is locked FOR UPDATE above, before any grant row.
		if c.GrantsRevoked, err = revokeCrossingGrants(ctx, q, u); err != nil {
			return err
		}
		rows, err := q.DeleteCrossingShares(ctx, userID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			c.Ended = append(c.Ended, EndedShare{Account: r.Account, Owner: r.Owner, User: r.UserName})
		}
		c.Changed = true
		// The user's accounts now count for the new group: a snapshot
		// moves their bytes (locked last, after every row above).
		if err := requestUsageRefresh(ctx, q); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil {
			e.GroupID = &groupID
			e.Detail("from_group", map[string]any{"id": from.ID, "name": from.Name})
			e.Detail("to_group", map[string]any{"id": to.ID, "name": to.Name})
			e.Detail("shares_ended", c.Ended)
			e.Detail("grants_revoked", c.GrantsRevoked)
		}
		return nil
	})
	if err != nil {
		return GroupChange{}, moveRefused(err)
	}
	return c, nil
}

// AccountStoreID returns the message store the account's saves write
// into (#35, part 2): its own store, or its group's when the group
// deduplicates.
func (s *Store) AccountStoreID(ctx context.Context, account int64) (int64, error) {
	id, err := s.q.AccountStoreID(ctx, account)
	if isNoRows(err) {
		return 0, ErrNotFound
	}
	return id, err
}
