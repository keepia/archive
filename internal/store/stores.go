package store

import (
	"context"
	"fmt"
)

// Message stores (#35, part 2): every account writes into one store, its
// own or its customer group's when the group deduplicates
// (accounts.store_id, chosen by account_store_for in migration 00048). A
// store reuses another store's row only through a holding
// (store_holdings), which the location trigger keeps equal to the
// aggregate of the locations.

// The kinds of StoreSharing.
const (
	// SharingShared: a row of an active store with a location of an
	// account of another customer group than the store's. Never
	// legitimate.
	SharingShared = "shared"
	// SharingStray: a location on another store's row without a holding,
	// a holding that differs from the aggregate of the locations, or a
	// holding of a store that has a row of its own of the hash.
	SharingStray = "stray"
	// SharingPending: the open work of the split and the separations
	// (part 3): a row with more than one holding, a held row of an active
	// store, an account on the store of a group that chose "not allowed".
	SharingPending = "pending"
)

// SharingEntry is one finding of StoreSharing.
type SharingEntry struct {
	Kind string
	// Store is the store of the row (for "switch", the account's store).
	Store  int64
	SHA256 string
	// Account is the account of a "shared" location.
	Account int64
	// Holder, Held and Counted describe a "stray" holding: the holding
	// store, its count and the count of the locations.
	Holder        int64
	Held, Counted int
	// Reason is the cause of a "pending" entry: holders, active or switch.
	Reason string
}

func (e SharingEntry) String() string {
	switch e.Kind {
	case SharingShared:
		return fmt.Sprintf("shared: row (%d, %s) has a location of account %d of another group", e.Store, e.SHA256, e.Account)
	case SharingStray:
		return fmt.Sprintf("stray: store %d holds row (%d, %s) %d times, its locations count %d", e.Holder, e.Store, e.SHA256, e.Held, e.Counted)
	default:
		return fmt.Sprintf("pending (%s): store %d %s", e.Reason, e.Store, e.SHA256)
	}
}

// StoreSharing lists what keeps the message stores from being apart: rows
// shared across groups, holdings that do not match the locations, and the
// open work of part 3. Tests check that it is empty after every write
// path; three full scans, not for a request path.
func (s *Store) StoreSharing(ctx context.Context) ([]SharingEntry, error) {
	var out []SharingEntry
	shared, err := s.q.StoreSharingShared(ctx)
	if err != nil {
		return nil, fmt.Errorf("store sharing: %w", err)
	}
	for _, r := range shared {
		out = append(out, SharingEntry{Kind: SharingShared, Store: r.StoreID, SHA256: r.Sha256, Account: r.AccountID})
	}
	stray, err := s.q.StoreSharingStray(ctx)
	if err != nil {
		return nil, fmt.Errorf("store sharing: %w", err)
	}
	for _, r := range stray {
		out = append(out, SharingEntry{Kind: SharingStray, Store: r.RowStoreID, SHA256: r.Sha256,
			Holder: r.Holder, Held: int(r.Held), Counted: int(r.Counted)})
	}
	pending, err := s.q.StoreSharingPending(ctx)
	if err != nil {
		return nil, fmt.Errorf("store sharing: %w", err)
	}
	for _, r := range pending {
		out = append(out, SharingEntry{Kind: SharingPending, Store: r.RowStoreID, SHA256: r.Sha256, Reason: r.Reason})
	}
	return out, nil
}

// MessageCopies returns the keys of the copies of a hash, one per store
// that has a row of it, by store.
func (s *Store) MessageCopies(ctx context.Context, sha256 string) ([]MessageKey, error) {
	ids, err := s.q.MessageCopies(ctx, sha256)
	if err != nil {
		return nil, err
	}
	out := make([]MessageKey, len(ids))
	for i, id := range ids {
		out[i] = MessageKey{Store: id, SHA256: sha256}
	}
	return out, nil
}

// CopyNumber is a row of a hash: its store, its seq and the seq of the
// row it was split from (0 for none).
type CopyNumber struct {
	Store, Seq, SplitFrom int64
}

// MessageCopyNumbers returns the rows of a hash by seq, for the
// attestation check.
func (s *Store) MessageCopyNumbers(ctx context.Context, sha256 string) ([]CopyNumber, error) {
	rows, err := s.q.MessageCopyNumbers(ctx, sha256)
	if err != nil {
		return nil, err
	}
	out := make([]CopyNumber, len(rows))
	for i, r := range rows {
		out[i] = CopyNumber{Store: r.StoreID, Seq: r.Seq, SplitFrom: r.SplitFromSeq}
	}
	return out, nil
}
