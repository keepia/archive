package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/pklnx/archivum/internal/store/db"
)

// Content encryption states of an account (accounts.content_encryption,
// #22). Part 3 builds the switch; until then every account is off.
const (
	ContentOff       = "off"
	ContentEnabling  = "enabling"
	ContentOn        = "on"
	ContentDisabling = "disabling"
)

// ContentKey is a content key that is not retired: its id, the data key
// of encryption at rest it is wrapped under, and the wrapped key.
type ContentKey struct {
	ID        uint16
	DataKeyID uint32
	Wrapped   []byte
	CreatedAt time.Time
}

func contentKeyOf(r db.LiveContentKeysRow) (ContentKey, error) {
	if r.ID <= 0 || r.DataKeyID <= 0 || r.DataKeyID > math.MaxUint32 {
		return ContentKey{}, fmt.Errorf("content key %d: ids out of range", r.ID)
	}
	return ContentKey{ID: uint16(r.ID), DataKeyID: uint32(r.DataKeyID), Wrapped: r.Wrapped, CreatedAt: r.CreatedAt}, nil
}

// LiveContentKeys lists the content keys that are not retired, oldest
// first; the last is the current one.
func (s *Store) LiveContentKeys(ctx context.Context) ([]ContentKey, error) {
	rows, err := s.q.LiveContentKeys(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]ContentKey, 0, len(rows))
	for _, r := range rows {
		k, err := contentKeyOf(r)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// ContentKeyWrap wraps a new content key with the id it gets and returns
// the data key id it is wrapped under and the wrapped key.
type ContentKeyWrap func(id uint16) (dataKeyID uint32, wrapped []byte, err error)

// EnsureContentKey returns the current content key's id, creating one
// with wrap when none is live (created). Creating, rewrapping and retiring
// content keys are serialized by a table lock, so two callers never both
// create one.
func (s *Store) EnsureContentKey(ctx context.Context, wrap ContentKeyWrap) (id uint16, created bool, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		if err := q.LockContentKeys(ctx); err != nil {
			return err
		}
		id, created, err = ensureContentKey(ctx, q, wrap)
		return err
	})
	return id, created, err
}

// ensureContentKey is EnsureContentKey in the caller's transaction, which
// holds the content keys lock (LockContentKeys). With wrap nil it creates
// none and returns id 0 when none is live.
func ensureContentKey(ctx context.Context, q *db.Queries, wrap ContentKeyWrap) (id uint16, created bool, err error) {
	live, err := q.LiveContentKeys(ctx)
	if err != nil {
		return 0, false, err
	}
	if len(live) > 0 {
		return uint16(live[len(live)-1].ID), false, nil //nolint:gosec // CHECK (id > 0) on a SMALLINT
	}
	if wrap == nil {
		return 0, false, nil
	}
	id, err = newContentKey(ctx, q, wrap)
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// ContentKeyRewrap returns the new data key id and wrapped form of k, and
// false when k stays as it is.
type ContentKeyRewrap func(k ContentKey) (dataKeyID uint32, wrapped []byte, changed bool, err error)

// RewrapContentKeys calls rewrap for every live content key and stores
// the new wrapping, in one transaction under the content keys' lock; it
// returns how many changed. `encryption rekey` rewraps them under the new
// data key before it deletes the old one.
func (s *Store) RewrapContentKeys(ctx context.Context, rewrap ContentKeyRewrap) (int, error) {
	changed := 0
	err := s.inTx(ctx, func(q *db.Queries) error {
		changed = 0
		if err := q.LockContentKeys(ctx); err != nil {
			return err
		}
		live, err := q.LiveContentKeys(ctx)
		if err != nil {
			return err
		}
		for _, r := range live {
			k, err := contentKeyOf(r)
			if err != nil {
				return err
			}
			dk, wrapped, ok, err := rewrap(k)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if err := one(q.RewrapContentKey(ctx, db.RewrapContentKeyParams{ID: r.ID, DataKeyID: int64(dk), Wrapped: wrapped})); err != nil {
				return fmt.Errorf("content key %d: %w", k.ID, err)
			}
			changed++
		}
		return nil
	})
	return changed, err
}

// ContentAccount is an account whose content encryption is not off.
type ContentAccount struct {
	ID    int64
	Name  string
	Owner string // "" without an owner
	State string
}

// ContentInUseError means content encryption is still in use, so encryption at
// rest cannot be turned off: accounts are not off, sealed values exist, or
// a customer group's encryption default is on (#22, part 3b).
type ContentInUseError struct {
	Accounts []ContentAccount
	Tables   []string // the tables that hold a sealed value
	Groups   []string // the groups whose encryption default is on
}

func (e *ContentInUseError) Error() string {
	var parts []string
	if len(e.Accounts) > 0 {
		names := make([]string, len(e.Accounts))
		for i, a := range e.Accounts {
			names[i] = fmt.Sprintf("%q", a.Name)
			if a.Owner != "" {
				names[i] += " of " + a.Owner
			}
			names[i] += " (" + a.State + ")"
		}
		parts = append(parts, "the content encryption of these accounts is not off: "+strings.Join(names, ", "))
	}
	if len(e.Tables) > 0 {
		parts = append(parts, "sealed values exist in "+strings.Join(e.Tables, ", "))
	}
	if len(e.Groups) > 0 {
		names := make([]string, len(e.Groups))
		for i, g := range e.Groups {
			names[i] = fmt.Sprintf("%q", g)
		}
		parts = append(parts, "the encryption default of these customer groups is on (./archivum group set-encryption NAME --default off): "+strings.Join(names, ", "))
	}
	return "content encryption is in use: " + strings.Join(parts, "; ")
}

// RetireContentKeysUnused retires every live content key, clearing its
// wrapped form, unless an account's content encryption is not off, a
// sealed value exists or a group's encryption default is on: then it changes nothing and returns a
// *ContentInUseError naming them. `encryption disable` runs it before it
// turns encryption at rest off. It holds the content keys' lock, which a
// switch on takes too (it checks encryption at rest and creates or reads
// the current key), so a switch on that committed first is seen here. A
// switch on between it and the move to decrypting is seen by the move
// (SetBlobEncryption runs the same check in its transaction); one after
// finds encryption at rest not on.
func (s *Store) RetireContentKeysUnused(ctx context.Context) (retired int64, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		retired, err = retireContentKeysUnused(ctx, q)
		return err
	})
	return retired, err
}

// CheckContentUnused returns a *ContentInUseError while an account's
// content encryption is not off, a sealed value exists or a group's
// encryption default is on, and changes nothing: `encryption disable`
// refuses with it before it opens the keyring. The move to decrypting
// checks again and retires the keys (SetBlobEncryption), after the archive
// key opened the keyring.
func (s *Store) CheckContentUnused(ctx context.Context) error {
	return contentInUse(ctx, s.q)
}

// retireContentKeysUnused is RetireContentKeysUnused in the caller's
// transaction.
func retireContentKeysUnused(ctx context.Context, q *db.Queries) (int64, error) {
	if err := q.LockContentKeys(ctx); err != nil {
		return 0, err
	}
	if err := contentInUse(ctx, q); err != nil {
		return 0, err
	}
	return q.RetireContentKeys(ctx)
}

// contentInUse returns a *ContentInUseError naming what still uses content
// encryption, nil when nothing does.
func contentInUse(ctx context.Context, q *db.Queries) error {
	accs, err := q.ContentEncryptedAccounts(ctx)
	if err != nil {
		return err
	}
	tables, err := q.SealedContentTables(ctx)
	if err != nil {
		return err
	}
	// A group default on would create encrypted accounts without a
	// content key (SetGroupEncryption sets it under the content keys lock,
	// which the retirement holds).
	groups, err := q.GroupsWithEncryptionDefault(ctx)
	if err != nil {
		return err
	}
	if len(accs) == 0 && len(tables) == 0 && len(groups) == 0 {
		return nil
	}
	inUse := &ContentInUseError{Tables: tables, Groups: groups}
	for _, a := range accs {
		c := ContentAccount{ID: a.ID, Name: a.Name, State: a.ContentEncryption}
		if a.Owner != nil {
			c.Owner = *a.Owner
		}
		inUse.Accounts = append(inUse.Accounts, c)
	}
	return inUse
}
