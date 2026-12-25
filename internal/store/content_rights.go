package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// The rights of a switch of content encryption, the group default and
// lock, and the reseal after `encryption rekey` (#22, part 3b;
// pklnx/archivum#110).
//
// Who may switch (maintainer decision 2 on #22): switching off only the
// account's owner (the web UI, with the step-up) and the operator (the
// CLI); switching on the owner of an account on its own store, an admin
// and the operator, and on a group store only an admin and the operator,
// since that runs a separation. The web checks the caller's role; the
// store checks, under the account's lock, what the role cannot know
// alone: that the account still has that owner (ContentSwitchOptions.
// Owner), that it is still on its own store (NoSeparation), and the lock
// of the owner's group.
//
// Lock order: the content keys (a switch on, a group default on), then the
// table of users' own tags and notes when the first key is to be created
// (pklnx/archivum#269), then the account FOR UPDATE, then the owner's users row FOR SHARE, then the
// owner's group FOR SHARE (the order of account_store_for);
// SetGroupEncryption takes the content keys and that table (for a default
// on) and then the group FOR UPDATE, and nothing after it.

// ErrContentOwnerOnly means that only the account's owner switches its
// content encryption off (and, without being an admin, on).
var ErrContentOwnerOnly = errors.New("only the account's owner can switch its content encryption off")

// ErrContentNeedsAdmin means that the account writes into its group's
// message store, so switching on runs a separation, which only an admin or
// the operator starts.
var ErrContentNeedsAdmin = errors.New("the account uses its group's message store; only an admin or the operator can switch its content encryption on")

// ContentLockedError means that the owner's customer group locks switching
// content encryption off.
type ContentLockedError struct {
	GroupID int64
	Group   string
}

func (e *ContentLockedError) Error() string {
	return fmt.Sprintf("customer group %q locks switching content encryption off", e.Group)
}

// ContentSwitchOptions are the rights a switch is made with.
type ContentSwitchOptions struct {
	// Owner, when not 0, is the user who switches as the account's owner:
	// the switch is refused (ErrContentOwnerOnly) unless the account is
	// still theirs when it is locked.
	Owner int64
	// NoSeparation refuses switching on an account that writes into its
	// group's store (ErrContentNeedsAdmin): an owner who is not an admin.
	NoSeparation bool
}

// checkContentLock refuses with a *ContentLockedError when the owner of
// the account, which the caller holds FOR UPDATE, is in a group that locks
// switching off. It reads the owner's users row and then the group FOR
// SHARE: a lock set in flight (SetGroupEncryption, FOR UPDATE) or a move
// of the owner in flight is waited for and then seen. An account without
// an owner has no group and is never locked.
func checkContentLock(ctx context.Context, q *db.Queries, accountID int64) error {
	owner, err := q.AccountOwnerForSwitch(ctx, accountID)
	if err != nil {
		return err
	}
	if owner == nil {
		return nil
	}
	gid, err := q.OwnerGroupForShare(ctx, *owner)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	g, err := q.GroupEncryptionForShare(ctx, gid)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if g.EncryptionLocked {
		return &ContentLockedError{GroupID: g.ID, Group: g.Name}
	}
	return nil
}

// checkContentOwner refuses unless user owns the account, which the caller
// holds FOR UPDATE.
func checkContentOwner(ctx context.Context, q *db.Queries, accountID, user int64) error {
	owner, err := q.AccountOwnerForSwitch(ctx, accountID)
	if err != nil {
		return err
	}
	if owner == nil || *owner != user {
		return ErrContentOwnerOnly
	}
	return nil
}

// ContentSwitchLock reads, without a lock, whether switching the account
// off is refused by its owner's group (a *ContentLockedError), for the
// API's answer before the step-up: a refused caller spends no login
// attempt. The switch reads it again under its locks.
func (s *Store) ContentSwitchLock(ctx context.Context, accountID int64) error {
	g, err := s.q.AccountEncryptionLock(ctx, accountID)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if g.EncryptionLocked {
		return &ContentLockedError{GroupID: g.ID, Group: g.Name}
	}
	return nil
}

// ContentSwitchAllowed reads, without a lock, whether a switch on with opts
// would be refused or change nothing, with the errors of
// SwitchContentEncryptionAs, which checks again under its locks. So a
// request that is refused waits for no lock and for no other switch.
func (s *Store) ContentSwitchAllowed(ctx context.Context, accountID int64, opts ContentSwitchOptions) error {
	if err := atRestOn(ctx, s.q); err != nil {
		return err
	}
	acc, err := s.AccountContentState(ctx, accountID)
	if err != nil {
		return err
	}
	if opts.Owner != 0 {
		if err := checkContentOwner(ctx, s.q, accountID, opts.Owner); err != nil {
			return err
		}
	}
	if acc.State == ContentOn || acc.State == ContentEnabling {
		return ErrContentUnchanged
	}
	if !acc.OwnStore && opts.NoSeparation {
		return ErrContentNeedsAdmin
	}
	return nil
}

// contentKeyPlaces is how many requests at a time may create the first
// content key.
const contentKeyPlaces = 1

// ContentKeyPlace waits for the one place of a switch on or a group default
// on in this process, or for the end of ctx, without a connection. Creating
// the first content key seals all users' own tags and notes, which can take
// minutes: the others wait here and then find the key. release may be
// called more than once.
func (s *Store) ContentKeyPlace(ctx context.Context) (release func(), err error) {
	return waitSlot(ctx, s.keyWait, &s.keyParked)
}

// ContentKeyWaiters returns how many wait in ContentKeyPlace. For tests and
// diagnostics.
func (s *Store) ContentKeyWaiters() int { return int(s.keyParked.Load()) }

// Group encryption settings (group.encryption): which one a change sets.
const (
	GroupEncryptionDefault = "default"
	GroupEncryptionLock    = "lock"
	// GroupNoOfflineCopies rules out offline copies of the group's
	// encrypted accounts (OfflineScope).
	GroupNoOfflineCopies = "no_offline_copies"
)

// GroupEncryptionChange is what SetGroupEncryption did.
type GroupEncryptionChange struct {
	Group    string
	Setting  string
	From, To bool
	// Changed is false when the setting had that value already.
	Changed bool
	// KeyCreated: the first content key was created for the default.
	KeyCreated bool
	// Disabling are the group's accounts whose switch off runs, which a
	// lock set now does not stop (only for the lock set on).
	Disabling []ContentAccount
}

// SetGroupEncryption sets a customer group's encryption default, its lock
// or "no offline copies" (setting GroupEncryptionDefault,
// GroupEncryptionLock or GroupNoOfflineCopies). The default on
// needs encryption at rest on (*AtRestNotOnError) and creates the first
// content key with wrap when none is live (wrap nil: ErrNoContentKey), in
// the same transaction under the content keys lock, which `encryption
// disable` takes too: it refuses while a default is on, so no account is
// created encrypted without a content key. The key, and with it the sealing
// of all users' own tags and notes, comes last, after every refusal. The group is locked FOR UPDATE,
// which waits for account inserts and switches off that read it FOR
// SHARE. The pending audit entry (group.encryption) gets the group, the
// setting, and the old and new value; an unchanged setting writes none.
func (s *Store) SetGroupEncryption(ctx context.Context, id int64, setting string, value bool, wrap ContentKeyWrap) (GroupEncryptionChange, error) {
	switch setting {
	case GroupEncryptionDefault, GroupEncryptionLock, GroupNoOfflineCopies:
	default:
		return GroupEncryptionChange{}, fmt.Errorf("unknown group encryption setting %q", setting)
	}
	var c GroupEncryptionChange
	err := s.inTx(ctx, func(q *db.Queries) error {
		c = GroupEncryptionChange{Setting: setting, To: value}
		var key uint16 // the live content key of a default on; 0 creates the first
		defaultOn := setting == GroupEncryptionDefault && value
		if defaultOn {
			if err := q.LockContentKeys(ctx); err != nil {
				return err
			}
			if err := atRestOn(ctx, q); err != nil {
				return err
			}
			var err error
			if key, err = firstContentKey(ctx, q, wrap); err != nil {
				return err
			}
		}
		g, err := q.LockGroup(ctx, id)
		if isNoRows(err) {
			return ErrUnknownGroup
		}
		if err != nil {
			return err
		}
		auditGroup(ctx, g)
		c.Group = g.Name
		switch setting {
		case GroupEncryptionDefault:
			c.From = g.EncryptionDefault
		case GroupEncryptionLock:
			c.From = g.EncryptionLocked
		case GroupNoOfflineCopies:
			c.From = g.NoOfflineCopies
		}
		if c.From == value {
			skipAudit(ctx)
			return nil
		}
		switch setting {
		case GroupEncryptionDefault:
			err = one(q.SetGroupEncryptionDefault(ctx, db.SetGroupEncryptionDefaultParams{ID: id, EncryptionDefault: value}))
		case GroupEncryptionLock:
			err = one(q.SetGroupEncryptionLocked(ctx, db.SetGroupEncryptionLockedParams{ID: id, EncryptionLocked: value}))
		case GroupNoOfflineCopies:
			err = one(q.SetGroupNoOfflineCopies(ctx, db.SetGroupNoOfflineCopiesParams{ID: id, NoOfflineCopies: value}))
		}
		if err != nil {
			return err
		}
		c.Changed = true
		if setting == GroupEncryptionLock && value {
			rows, err := q.GroupDisablingAccounts(ctx, id)
			if err != nil {
				return err
			}
			for _, r := range rows {
				c.Disabling = append(c.Disabling, ContentAccount{Name: r.Name, Owner: r.Owner, State: ContentDisabling})
			}
		}
		if defaultOn && key == 0 {
			if _, err := newContentKey(ctx, q, wrap, nil); err != nil {
				return fmt.Errorf("content key: %w", err)
			}
			c.KeyCreated = true
		}
		if e := auditFrom(ctx); e != nil {
			e.Detail("setting", setting)
			e.Detail("from", c.From)
			e.Detail("to", value)
			if c.KeyCreated {
				e.Detail("content_key_created", true)
			}
		}
		return nil
	})
	if err != nil {
		return GroupEncryptionChange{}, err
	}
	return c, nil
}

// AccountEncryption is an account's content encryption as GET
// /api/accounts shows it.
type AccountEncryption struct {
	State string
	// OwnStore: the account writes into a store of its own (switching on
	// runs no separation).
	OwnStore bool
	// Locked: the owner's group locks switching off.
	Locked bool
	// Run is the open run of the job content_crypt, nil without one.
	Run *AccountEncryptionRun
}

// AccountEncryptionRun is an open run's progress.
type AccountEncryptionRun struct {
	Direction   string
	Total, Done int64
	// Waiting is why the run waits ("" while it works), WaitingRows for
	// how many rows.
	Waiting     string
	WaitingRows int64
}

// OwnedAccountsEncryption returns the content encryption of the user's
// accounts, by account id.
func (s *Store) OwnedAccountsEncryption(ctx context.Context, owner int64) (map[int64]AccountEncryption, error) {
	rows, err := s.q.OwnedAccountsEncryption(ctx, &owner)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]AccountEncryption, len(rows))
	for _, r := range rows {
		e := AccountEncryption{State: r.ContentEncryption, OwnStore: r.OwnStore, Locked: r.Locked}
		if r.Direction != nil {
			e.Run = &AccountEncryptionRun{Direction: *r.Direction, Total: derefInt(r.RowsTotal), Done: derefInt(r.RowsDone),
				Waiting: deref(r.Waiting), WaitingRows: derefInt(r.WaitingRows)}
		}
		out[r.ID] = e
	}
	return out, nil
}

// ContentKeysRekeyed is what RekeyContentKeys did.
type ContentKeysRekeyed struct {
	// Created is the new content key, 0 when none was created (no key
	// was live, or the newest is under the current data key already: a
	// rerun).
	Created uint16
	// Rewrapped counts the keys wrapped under the current data key.
	Rewrapped int
	// Resealed are the accounts whose rows are sealed again under the
	// new key in the background.
	Resealed []int64
	// Retired counts the old keys retired because no row names them.
	Retired int64
}

// RekeyContentKeys is the content keys' part of `encryption rekey`, in one
// transaction under the content keys lock, before any old data key is
// deleted: it rewraps every live key with rewrap; when keys are live and
// the newest was not under curDataKey yet, it queues the reseal of every
// account that is on (a reseal run) or enabling (its run seals under the
// current key anyway) and creates a new content key with wrap (after a
// leak, an old data key with an old copy of content_keys would otherwise
// open the content of later rows), under which it seals users' own tags and
// notes at once; and it retires the old keys no row names. A tag and note
// that does not open stays as it is and keeps its key. A rerun finds the new key under curDataKey and only rewraps.
// Rekey runs offline, so every serve and worker started afterwards seals
// under the new key, and an old key gets no new rows.
func (s *Store) RekeyContentKeys(ctx context.Context, curDataKey uint32, wrap ContentKeyWrap, rewrap ContentKeyRewrap) (ContentKeysRekeyed, error) {
	var out ContentKeysRekeyed
	err := s.inTx(ctx, func(q *db.Queries) error {
		out = ContentKeysRekeyed{}
		if err := q.LockContentKeys(ctx); err != nil {
			return err
		}
		live, err := q.LiveContentKeys(ctx)
		if err != nil {
			return err
		}
		create := len(live) > 0 && live[len(live)-1].DataKeyID != int64(curDataKey)
		if create {
			if wrap == nil {
				return ErrNoContentKey
			}
			if err := q.LockAnnotationForms(ctx); err != nil {
				return err
			}
		}
		old := contentcrypt.NewKeys()
		for _, r := range live {
			k, err := contentKeyOf(r)
			if err != nil {
				return err
			}
			w, ok, err := rewrap(k)
			if err != nil {
				return err
			}
			if create {
				if err := old.Add(k.ID, w.Key); err != nil {
					return fmt.Errorf("content key %d: %w", k.ID, err)
				}
			}
			clear(w.Key)
			if !ok {
				continue
			}
			if err := one(q.RewrapContentKey(ctx, db.RewrapContentKeyParams{ID: r.ID, DataKeyID: int64(w.DataKeyID), Wrapped: w.Wrapped})); err != nil {
				return fmt.Errorf("content key %d: %w", k.ID, err)
			}
			out.Rewrapped++
		}
		if create {
			if out.Resealed, err = queueReseal(ctx, q); err != nil {
				return err
			}
			if out.Created, err = newContentKey(ctx, q, wrap, old); err != nil {
				return fmt.Errorf("new content key: %w", err)
			}
		}
		out.Retired, err = retireOldContentKeys(ctx, q)
		return err
	})
	if err != nil {
		return ContentKeysRekeyed{}, err
	}
	return out, nil
}

// newContentKey creates a content key with wrap; it becomes the current
// one, and all users' own tags and notes are sealed under it in the same
// transaction, so that none is ever in plaintext beside a live key. The
// caller holds the content keys lock and the lock on the forms of these
// entries (LockAnnotationForms). old are the opened live keys, nil for none.
func newContentKey(ctx context.Context, q *db.Queries, wrap ContentKeyWrap, old *contentcrypt.Keys) (uint16, error) {
	next, err := q.NextContentKeyID(ctx)
	if err != nil {
		return 0, err
	}
	if next > 1<<15-1 {
		return 0, errors.New("no content key id left")
	}
	id := uint16(next) //nolint:gosec // checked above
	w, err := wrap(id)
	if err != nil {
		return 0, err
	}
	keys := contentcrypt.NewKeys()
	err = keys.Add(id, w.Key)
	clear(w.Key)
	if err != nil {
		return 0, err
	}
	if err := q.InsertContentKey(ctx, db.InsertContentKeyParams{ID: int16(next), DataKeyID: int64(w.DataKeyID), Wrapped: w.Wrapped}); err != nil { //nolint:gosec // checked above
		return 0, err
	}
	if err := convertAnnotations(ctx, q, old, keys); err != nil {
		return 0, fmt.Errorf("seal users' own tags and notes: %w", err)
	}
	return id, nil
}

// queueReseal queues the job content_crypt for every account that is on
// or enabling, locked FOR UPDATE (after the content keys lock, the order
// of a switch): an account that is on gets a reseal run, unless it has an
// open reseal run; an open run of another direction, left over from a
// switch that ended without closing it (a crash between), ends as
// superseded first, as it would otherwise end as done and leave the rows
// under the old key. An enabling one keeps its run, whose end condition
// already wants every row under the current key.
func queueReseal(ctx context.Context, q *db.Queries) ([]int64, error) {
	accs, err := q.AccountsForReseal(ctx)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, a := range accs {
		if a.ContentEncryption == ContentOn {
			run, err := q.OpenContentCryptRun(ctx, a.ID)
			switch {
			case err == nil && run.Direction == ContentRunReseal:
			case err == nil || isNoRows(err):
				if err == nil {
					if _, err := q.EndContentCryptRun(ctx, db.EndContentCryptRunParams{AccountID: a.ID, Outcome: "superseded"}); err != nil {
						return nil, err
					}
				}
				if err := q.StartContentCryptRun(ctx, db.StartContentCryptRunParams{AccountID: a.ID, Direction: ContentRunReseal}); err != nil {
					return nil, err
				}
			default:
				return nil, err
			}
		}
		j := ContentCryptJob(a.ID)
		if _, err := enqueueJobs(ctx, q, []NewJob{j}, true); err != nil {
			return nil, err
		}
		if _, err := q.RestartQueuedJob(ctx, db.RestartQueuedJobParams{Kind: JobContentCrypt, Key: j.Key, Payload: []byte("{}")}); err != nil {
			return nil, err
		}
		ids = append(ids, a.ID)
	}
	return ids, nil
}

// ContentRunReseal is the direction of a reseal run.
const ContentRunReseal = "reseal"

// RetireOldContentKeys retires every live content key but the current one
// that no row names, clearing its wrapped form; it returns how many. The
// job content_crypt runs it when a run ends, so the keys a reseal or a
// switch off left unused go. Only `encryption rekey` creates a key beside
// a live one, offline, so no process seals under an old key afterwards.
func (s *Store) RetireOldContentKeys(ctx context.Context) (int64, error) {
	var n int64
	err := s.inTx(ctx, func(q *db.Queries) error {
		if err := q.LockContentKeys(ctx); err != nil {
			return err
		}
		var err error
		n, err = retireOldContentKeys(ctx, q)
		return err
	})
	return n, err
}

// retireOldContentKeys is RetireOldContentKeys under the content keys
// lock the caller holds.
func retireOldContentKeys(ctx context.Context, q *db.Queries) (int64, error) {
	live, err := q.LiveContentKeys(ctx)
	if err != nil || len(live) < 2 {
		return 0, err
	}
	var n int64
	for _, k := range live[:len(live)-1] {
		used, err := q.ContentKeyInUse(ctx, k.ID)
		if err != nil {
			return n, err
		}
		if !used {
			if used, err = q.AnnotationKeyInUse(ctx, k.ID); err != nil {
				return n, err
			}
		}
		if used {
			continue
		}
		m, err := q.RetireContentKey(ctx, k.ID)
		if err != nil {
			return n, fmt.Errorf("retire content key %s: %w", strconv.Itoa(int(k.ID)), err)
		}
		n += m
	}
	return n, nil
}

func derefInt(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
