package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/pklnx/archivum/internal/store/db"
)

// The storage split, the choice for waiting groups and the separation
// (#35, part 3; migration 00049). Rows of a retired store (store 0, and a
// group store after a "not allowed" choice) that several stores hold
// through store_holdings are split: the holder of the row's lowest
// location id keeps the row, every other holder gets a copy of its own.
// A store switch moves an account from its group's store to a store of
// its own and turns its locations on other stores' rows into holdings;
// the separation then gives the account rows of its own, by a move (only
// its locations on the row) or a copy. No job ever deletes a message row.
// The files are written by the caller (internal/archive) before each
// row's transaction.

// Job kinds and keys of part 3.
const (
	// JobStoreSplit splits the rows of retired stores that several stores
	// hold. One job, key StoreSplitKey.
	JobStoreSplit = "store_split"
	// JobStoreSeparate gives one account (key "a<account id>") its rows,
	// or switches the accounts of a group that chose "not allowed" (key
	// "g<group id>").
	JobStoreSeparate = "store_separate"
	// StoreSplitKey is the key of the split job.
	StoreSplitKey = "v1"
	// StoreJobMaxAttempts: the split and the separations retry (a pause at
	// disk_low, a deferred row) for days rather than fail.
	StoreJobMaxAttempts = 100
)

// SplitJob is the split job to enqueue.
func SplitJob() NewJob {
	return NewJob{Kind: JobStoreSplit, Key: StoreSplitKey, Priority: PriorityBackfill, MaxAttempts: StoreJobMaxAttempts}
}

// SeparateAccountJob is the separation job of an account whose store
// switch made store `to`; the payload names it.
func SeparateAccountJob(accountID, to int64) NewJob {
	return NewJob{Kind: JobStoreSeparate, Key: "a" + strconv.FormatInt(accountID, 10),
		Priority: PriorityBackfill, MaxAttempts: StoreJobMaxAttempts,
		Payload: []byte(`{"to":` + strconv.FormatInt(to, 10) + `}`)}
}

// SeparateGroupJob is the job of a waiting group's "not allowed" choice:
// it switches every account on the group's store and retires the store.
func SeparateGroupJob(groupID int64) NewJob {
	return NewJob{Kind: JobStoreSeparate, Key: "g" + strconv.FormatInt(groupID, 10),
		Priority: PriorityBackfill, MaxAttempts: StoreJobMaxAttempts}
}

// ParseSeparateKey returns what a store_separate job is about: an account
// ("a<id>") or a group ("g<id>").
func ParseSeparateKey(key string) (account, group int64, ok bool) {
	if len(key) < 2 {
		return 0, 0, false
	}
	n, err := strconv.ParseInt(key[1:], 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != key[1:] {
		return 0, 0, false
	}
	switch key[0] {
	case 'a':
		return n, 0, true
	case 'g':
		return 0, n, true
	}
	return 0, 0, false
}

// SplitStatus is the progress of the storage split (store_split_state).
type SplitStatus struct {
	// StartedAt is nil before the first run; FinishedAt nil while a run
	// is going on.
	StartedAt, FinishedAt *time.Time
	// RowsTotal and BytesTotal are the rows of retired stores and their
	// bytes when the run started: what it examines.
	RowsTotal, BytesTotal int64
	RowsExamined          int64
	// Copies made and their bytes.
	Copies, BytesWritten int64
	// Skipped rows (a file that cannot be copied) and deferred ones (an
	// open deletion run or a message job holds them).
	Skipped, Deferred int64
}

// Running reports whether a run started and has not finished.
func (s SplitStatus) Running() bool { return s.StartedAt != nil && s.FinishedAt == nil }

// SplitStatus returns the progress of the storage split.
func (s *Store) SplitStatus(ctx context.Context) (SplitStatus, error) {
	r, err := s.q.SplitState(ctx)
	if err != nil {
		return SplitStatus{}, err
	}
	return SplitStatus{StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, RowsTotal: r.RowsTotal, BytesTotal: r.BytesTotal,
		RowsExamined: r.RowsExamined, Copies: r.Copies, BytesWritten: r.BytesWritten, Skipped: r.Skipped, Deferred: r.Deferred}, nil
}

// StartSplit resets the progress for a new walk: the rows of retired
// stores and their bytes, the examined, skipped and deferred rows at 0.
// The copies, their bytes and the figures per group are reset only for a
// new run (the last one finished); a run restarted before its end (./archivum
// storage split) keeps them, so its storage.split audit entries and status
// count every copy it made.
func (s *Store) StartSplit(ctx context.Context) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := q.ResetSplitGroups(ctx); err != nil {
			return err
		}
		return q.StartSplitState(ctx)
	})
}

// SplitCounts are what one batch of the split examined, skipped and
// deferred. Copies and their bytes are counted in each copy's transaction.
type SplitCounts struct {
	Examined, Skipped, Deferred int64
}

// AddSplitProgress adds a batch's counts to the progress.
func (s *Store) AddSplitProgress(ctx context.Context, c SplitCounts) error {
	return s.q.AddSplitState(ctx, db.AddSplitStateParams{Examined: c.Examined, Skipped: c.Skipped, Deferred: c.Deferred})
}

// FinishSplit ends a run: the progress gets its end, every group with
// copies in this run a storage.split entry in the audit log (the group's
// copies and bytes; accounts without a group, or of a group deleted
// meanwhile, one entry without a group), and a usage snapshot is
// requested, all in one transaction.
func (s *Store) FinishSplit(ctx context.Context) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := q.FinishSplitState(ctx); err != nil {
			return err
		}
		groups, err := q.SplitGroups(ctx)
		if err != nil {
			return err
		}
		for _, g := range groups {
			e := TargetedEntry(ActorCLI, "storage.split")
			e.Detail("by", JobStoreSplit)
			e.Detail("copies", g.Copies)
			e.Detail("bytes", g.Bytes)
			if g.GroupExists {
				id := g.GroupID
				e.GroupID = &id
				e.Detail("group_id", id)
			} else {
				e.NoGroup = true
				if g.GroupID != 0 {
					e.Detail("group_id", g.GroupID)
				}
			}
			if err := insertAudit(ctx, q, e, nil); err != nil {
				return fmt.Errorf("%w: %w", ErrAuditUnavailable, err)
			}
		}
		if len(groups) == 0 {
			return nil
		}
		return requestUsageRefresh(ctx, q)
	})
}

// SplitPending reports whether a row has more than one holding: the split
// has work. serve and worker queue the split at start while it has.
func (s *Store) SplitPending(ctx context.Context) (bool, error) { return s.q.SplitPending(ctx) }

// SplitRow is a row of a retired store the split examines.
type SplitRow struct {
	Seq  int64
	Key  MessageKey
	Size int64
	// Holders is the number of stores that hold the row: the split has
	// work for it only with two or more.
	Holders int
}

// SplitRows returns the rows of retired stores after seq after, in seq
// order, at most limit.
func (s *Store) SplitRows(ctx context.Context, after int64, limit int) ([]SplitRow, error) {
	rows, err := s.q.SplitRows(ctx, db.SplitRowsParams{AfterSeq: after, RowLimit: clampInt32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]SplitRow, len(rows))
	for i, r := range rows {
		out[i] = SplitRow{Seq: r.Seq, Key: MessageKey{Store: r.StoreID, SHA256: r.Sha256}, Size: r.Size, Holders: int(r.Holders)}
	}
	return out, nil
}

// RowHolders returns the stores whose accounts have locations on a row,
// the keeper (the holder of the lowest location id) first, read without
// a lock: which files to write before SettleRow.
func (s *Store) RowHolders(ctx context.Context, k MessageKey) ([]int64, error) {
	return s.q.RowHolders(ctx, db.RowHoldersParams{StoreID: k.Store, Sha256: k.SHA256})
}

// RowDeferred reports, without a lock, whether a row waits for something
// else (SettleRow's deferral: a pending candidate of an open deletion run,
// or a queued or running message job other than a queued OCR job), so
// that the split and the separation write no copy's file for a row they
// would not settle.
// SettleRow checks again under the row's lock.
func (s *Store) RowDeferred(ctx context.Context, k MessageKey) (bool, error) {
	return s.q.SplitRowDeferred(ctx, db.SplitRowDeferredParams{StoreID: k.Store, Sha256: k.SHA256})
}

// SettleMode says what SettleRow does with a row.
type SettleMode struct {
	// Separate is the store of a separation (0 for the split): for a row
	// of an active store it gets the row (a move, when only its accounts
	// have locations on it) or a copy; for a row of a retired store the
	// split's rule applies.
	Separate int64
	// Separation is the store_separations row whose counters the moves
	// and copies go to, in the row's transaction (a separation); without
	// it the copies count in store_split_state and store_split_groups.
	Separation int64
	// Encrypt is the account store of an account whose content
	// encryption is being switched on (the job content_crypt, #22 part
	// 3a): a row of a retired store that only this store holds moves to
	// it (store_id and stored_path; the old file is queued in
	// blob_removals for grace), so that it can be sealed there. A row
	// another store holds too is left for the split, a row of an active
	// store for the separation.
	Encrypt int64
}

// SettleResult is what SettleRow did with a row.
type SettleResult struct {
	// Gone: the row no longer exists.
	Gone bool
	// Deferred: a pending candidate of an open deletion run or a queued or
	// running message job (not a queued OCR job) holds the row; nothing
	// changed.
	Deferred bool
	// Missing are the stores that need a file before the row can be
	// settled (none was written, or it is gone); nothing changed. The
	// caller writes them and calls again.
	Missing []int64
	// Copies are the stores that got a copy, Moved the store the row
	// moved to (0 if none), Bytes the row's size.
	Copies []int64
	Moved  int64
	Bytes  int64
	// Used are the stores whose files the row now uses.
	Used []int64
}

// SettleRow splits or moves one row (#35, part 3) in one transaction,
// with the blob lock shared and the attestation fence (inWriteTx): the
// row FOR UPDATE, then its locations FOR UPDATE, then the holdings
// through the location trigger. paths names, per store, the file the
// caller wrote for it (blobstore.Put; its stored_path), and exists checks
// that it is still there, so that verify can never have moved it away as
// an orphan.
//
// The split's rule: the holder of the row's lowest location id keeps the
// row; every other holder gets a copy (InsertSplitCopy: the same
// created_at and index fields, split_from_seq, a new seq), its
// attachment text and extraction state, or a job for it, and its
// locations, which releases its holding. A separation's rule for a row
// of an active store (the group store the account left): when only the
// separating store's accounts have locations on it, the row moves
// (store_id and stored_path; the old file is queued in blob_removals for
// grace); otherwise the separating store gets a copy. No row is deleted.
func (s *Store) SettleRow(ctx context.Context, k MessageKey, mode SettleMode, paths map[int64]string,
	exists func(store int64) bool, grace time.Duration) (SettleResult, error) {
	var res SettleResult
	err := s.inWriteTx(ctx, true, func(q *db.Queries) error {
		res = SettleResult{}
		if err := s.checkBlobGeneration(ctx, q); err != nil {
			return err
		}
		// The accounts of the stores involved first, FOR KEY SHARE, in the
		// order every writer takes (the account, then its rows): a switch
		// of content encryption (the account FOR UPDATE, then a store
		// switch that locks the rows) never deadlocks with a move. The
		// holders are read without a lock here and checked under the
		// row's locks below.
		locked, err := q.RowHolders(ctx, db.RowHoldersParams{StoreID: k.Store, Sha256: k.SHA256})
		if err != nil {
			return err
		}
		locked = append(locked, nonZero(mode.Separate)...)
		locked = append(locked, nonZero(mode.Encrypt)...)
		accs, err := q.LockStoreAccounts(ctx, append(locked, k.Store))
		if err != nil {
			return fmt.Errorf("lock accounts: %w", err)
		}
		row, err := q.LockSplitRow(ctx, db.LockSplitRowParams{StoreID: k.Store, Sha256: k.SHA256})
		if isNoRows(err) {
			res.Gone = true
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock row (%d, %s): %w", k.Store, k.SHA256, err)
		}
		if err := q.LockQueuedOCRJobs(ctx, db.LockQueuedOCRJobsParams{StoreID: k.Store, Sha256: k.SHA256}); err != nil {
			return fmt.Errorf("lock OCR jobs: %w", err)
		}
		deferred, err := q.SplitRowDeferred(ctx, db.SplitRowDeferredParams{StoreID: k.Store, Sha256: k.SHA256})
		if err != nil {
			return err
		}
		if deferred {
			res.Deferred = true
			return nil
		}
		locs, err := q.LockRowHolders(ctx, db.LockRowHoldersParams{StoreID: k.Store, Sha256: k.SHA256})
		if err != nil {
			return err
		}
		var holders []int64 // by lowest location id: the keeper first
		for _, l := range locs {
			if !containsInt64(holders, l.Holder) {
				holders = append(holders, l.Holder)
			}
			if !containsInt64(locked, l.Holder) {
				// A holder came after the accounts were locked: look again
				// later, with its account locked first.
				res.Deferred = true
				return nil
			}
		}
		res.Bytes = row.Size
		retired, err := storeRetired(ctx, q, k.Store)
		if err != nil {
			return err
		}
		var copies []int64
		move := int64(0)
		switch {
		case mode.Encrypt != 0:
			if !retired || len(holders) != 1 || holders[0] != mode.Encrypt {
				return nil // the separation's or the split's, or gone meanwhile
			}
			// The account, locked above, may have been switched off since
			// the job read its state: then the row stays (the guard only
			// lets a row into an enabling account).
			if enabling, err := storeEnabling(ctx, q, accs, mode.Encrypt); err != nil || !enabling {
				return err
			}
			move = mode.Encrypt
		case mode.Separate != 0 && !retired:
			if !containsInt64(holders, mode.Separate) {
				return nil // its locations went meanwhile
			}
			if len(holders) == 1 {
				move = mode.Separate
			} else {
				copies = []int64{mode.Separate}
			}
		default:
			// A row of an active store keeps its own accounts' locations:
			// the split only works on retired stores.
			if !retired {
				return nil
			}
			for _, h := range holders[min(1, len(holders)):] {
				if h != k.Store {
					copies = append(copies, h)
				}
			}
		}
		for _, t := range append(append([]int64(nil), copies...), nonZero(move)...) {
			if _, ok := paths[t]; !ok || !exists(t) {
				res.Missing = append(res.Missing, t)
			}
		}
		if len(res.Missing) > 0 {
			return nil
		}
		for _, t := range copies {
			// The row itself here, in the function passed to inWriteTx:
			// it inserts into messages (TestAttestedWritesTakeFence).
			if _, err := q.InsertSplitCopy(ctx, db.InsertSplitCopyParams{ToStore: t, StoredPath: paths[t], FromStore: k.Store, Sha256: k.SHA256}); err != nil {
				return fmt.Errorf("copy (%d, %s) into store %d: %w", k.Store, k.SHA256, t, err)
			}
			if err := copyDependants(ctx, q, k, t, row.HasAttachment); err != nil {
				return err
			}
			res.Copies = append(res.Copies, t)
			res.Used = append(res.Used, t)
			if mode.Separation != 0 {
				continue
			}
			g, err := q.StoreGroup(ctx, t)
			if err != nil {
				return err
			}
			if err := q.CountSplitCopy(ctx, db.CountSplitCopyParams{GroupID: g, Bytes: row.Size}); err != nil {
				return err
			}
		}
		if move != 0 {
			if err := moveRow(ctx, q, k, move, paths[move], grace); err != nil {
				return err
			}
			res.Moved = move
			res.Used = append(res.Used, move)
		}
		if mode.Encrypt != 0 && move != 0 {
			return q.CountContentCryptMove(ctx, mode.Encrypt)
		}
		if mode.Separation != 0 && (move != 0 || len(copies) > 0) {
			return q.AddSeparation(ctx, db.AddSeparationParams{ID: mode.Separation, Moves: int64(len(nonZero(move))), Copies: int64(len(copies))})
		}
		return nil
	})
	if err != nil {
		return SettleResult{}, err
	}
	return res, nil
}

// storeEnabling reports whether the account of account store st, among
// the accounts locked (LockStoreAccounts), is switching content
// encryption on.
func storeEnabling(ctx context.Context, q *db.Queries, accs []db.LockStoreAccountsRow, st int64) (bool, error) {
	owner, err := q.StoreAccount(ctx, st)
	if err != nil || owner == nil {
		return false, err
	}
	for _, a := range accs {
		if a.ID == *owner {
			return a.ContentEncryption == ContentEnabling, nil
		}
	}
	return false, nil
}

// copyDependants completes store t's copy of row k in the caller's
// transaction, which holds the row and its locations and has inserted the
// copy: attachment text and state (or a job for them), then t's
// locations move to the copy.
func copyDependants(ctx context.Context, q *db.Queries, k MessageKey, t int64, hasAttachment bool) error {
	if err := q.CopyAttachmentTexts(ctx, db.CopyAttachmentTextsParams{ToStore: t, FromStore: k.Store, Sha256: k.SHA256}); err != nil {
		return fmt.Errorf("copy attachment text: %w", err)
	}
	n, err := q.CopyAttachmentState(ctx, db.CopyAttachmentStateParams{ToStore: t, FromStore: k.Store, Sha256: k.SHA256})
	if err != nil {
		return fmt.Errorf("copy extraction state: %w", err)
	}
	if n == 0 && hasAttachment {
		// The row's extraction is not done (its job is not queued or
		// running either: such rows are deferred): the copy gets its own.
		version, err := q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: t})
		if err != nil {
			return err
		}
		if version == 0 {
			if _, err := enqueueJobs(ctx, q, []NewJob{attachmentTextJob(MessageKey{Store: t, SHA256: k.SHA256}, PriorityBackfill)}, true); err != nil {
				return err
			}
		}
	}
	if err := queueMovedOCR(ctx, q, MessageKey{Store: t, SHA256: k.SHA256}); err != nil {
		return err
	}
	if _, err := q.MoveHolderLocations(ctx, db.MoveHolderLocationsParams{ToStore: t, FromStore: k.Store, Sha256: k.SHA256}); err != nil {
		return locationError(err)
	}
	return nil
}

// queueMovedOCR queues the OCR job of a copy or a moved row t whose parts
// still wait for OCR, in the caller's transaction. A queued OCR job does
// not defer a row (SplitRowDeferred), so a copy may inherit waiting parts
// without a job of its own; a moved row keeps its re-keyed job (locked by
// SettleRow, so no pool claimed it meanwhile), which this leaves as it
// is, and a moved row without one gets one. A failed one stays failed
// (`jobs retry attachment_ocr`); a running one runs again afterwards
// (RequeueIfRunning), as queueOCR asks.
func queueMovedOCR(ctx context.Context, q *db.Queries, t MessageKey) error {
	parts, err := q.AttachmentOCRPending(ctx, db.AttachmentOCRPendingParams{StoreID: t.Store, Sha256: t.SHA256})
	if err != nil || len(parts) == 0 {
		return err
	}
	j := attachmentOCRJob(t, PriorityBackfill)
	j.RequeueIfRunning = true
	if _, err := enqueueJobs(ctx, q, []NewJob{j}, false); err != nil {
		return fmt.Errorf("queue attachment OCR: %w", err)
	}
	return nil
}

// moveRow moves row k to store t (a separation), in the caller's
// transaction: the row with its dependants (the foreign keys cascade), the
// message jobs re-keyed to name the copy, and the old file queued for
// removal after grace.
func moveRow(ctx context.Context, q *db.Queries, k MessageKey, t int64, path string, grace time.Duration) error {
	n, err := q.MoveRowToStore(ctx, db.MoveRowToStoreParams{ToStore: t, StoredPath: path, FromStore: k.Store, Sha256: k.SHA256})
	if err != nil {
		return fmt.Errorf("move (%d, %s) to store %d: %w", k.Store, k.SHA256, t, err)
	}
	if n != 1 {
		return fmt.Errorf("move (%d, %s) to store %d: %w", k.Store, k.SHA256, t, ErrNotFound)
	}
	if err := q.RekeyMessageJobs(ctx, db.RekeyMessageJobsParams{ToStore: t, Sha256: k.SHA256, FromStore: k.Store}); err != nil {
		return fmt.Errorf("re-key the message jobs: %w", err)
	}
	if err := queueMovedOCR(ctx, q, MessageKey{Store: t, SHA256: k.SHA256}); err != nil {
		return err
	}
	return q.ScheduleBlobRemovals(ctx, db.ScheduleBlobRemovalsParams{Stores: []int64{k.Store}, Shas: []string{k.SHA256}, DueAt: time.Now().Add(grace)})
}

// storeRetired reports whether a store is retired.
func storeRetired(ctx context.Context, q *db.Queries, id int64) (bool, error) {
	r, err := q.MessageStoreRetired(ctx, id)
	if err != nil {
		return false, fmt.Errorf("message store %d: %w", id, err)
	}
	return r, nil
}

func containsInt64(s []int64, v int64) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func nonZero(v int64) []int64 {
	if v == 0 {
		return nil
	}
	return []int64{v}
}

// SwitchReason says why a store switch ran.
const (
	SwitchSeparate = "separate" // ./archivum user|account separate, the API
	SwitchChoice   = "choice"   // a waiting group's "not allowed" choice
)

// Switch is what a store switch did.
type Switch struct {
	Account int64
	// From is the group store the account left, To its own new store.
	From, To int64
	// Group is the group whose store it left.
	Group *int64
}

// ErrOwnStore is returned when an account to separate already writes
// into a store of its own.
var ErrOwnStore = errors.New("the account already has its own message store")

// SwitchStore moves an account from its group's message store to a new
// store of its own (#35, part 3; the function store_switch of migration
// 00049), in a transaction that holds the blob lock shared and the
// attestation fence (finding 18 of the plan review: retention and purge
// batches, which delete a location before its row, hold the blob lock
// exclusively, so they never run during a switch). It records the switch
// in store_separations and, for a separation, queues the account's
// separation job, in the same transaction. ErrOwnStore if the account
// already writes into its own store; ErrNotFound for an unknown account.
// The pending audit entry (account.storage_separate) gets the stores and
// "phase": "start".
func (s *Store) SwitchStore(ctx context.Context, accountID int64, reason string) (Switch, error) {
	var sw Switch
	err := s.inWriteTx(ctx, true, func(q *db.Queries) error {
		var (
			name string
			err  error
		)
		if sw, name, err = switchStore(ctx, q, accountID, reason); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil {
			e.SetTarget(TargetAccount, strconv.FormatInt(accountID, 10), name)
			e.Detail("phase", "start")
			e.Detail("reason", reason)
			e.Detail("from_store", sw.From)
			e.Detail("to_store", sw.To)
			if sw.Group != nil {
				g := *sw.Group
				e.GroupID = &g
			}
		}
		return nil
	})
	if err != nil {
		return Switch{}, err
	}
	return sw, nil
}

// switchStore is SwitchStore in the caller's transaction (inWriteTx with
// the blob lock), without its audit details; it returns the account's
// name as well.
func switchStore(ctx context.Context, q *db.Queries, accountID int64, reason string) (Switch, string, error) {
	sw := Switch{Account: accountID}
	info, err := q.AccountStoreInfo(ctx, accountID)
	if isNoRows(err) {
		return Switch{}, "", fmt.Errorf("account %d: %w", accountID, ErrNotFound)
	}
	if err != nil {
		return Switch{}, "", err
	}
	to, err := q.StoreSwitch(ctx, accountID)
	if err != nil {
		return Switch{}, "", fmt.Errorf("store switch of account %d: %w", accountID, err)
	}
	if to == 0 {
		return Switch{}, "", ErrOwnStore
	}
	sw.From, sw.To, sw.Group = info.StoreID, to, info.StoreGroup
	if _, err := q.InsertSeparation(ctx, db.InsertSeparationParams{AccountID: accountID, GroupID: info.StoreGroup,
		FromStore: info.StoreID, ToStore: to, Reason: reason}); err != nil {
		return Switch{}, "", err
	}
	var queue []NewJob
	if reason == SwitchSeparate {
		queue = append(queue, SeparateAccountJob(accountID, to))
	}
	if err := queueSplitIfShared(ctx, q, to, queue); err != nil {
		return Switch{}, "", err
	}
	return sw, info.Name, nil
}

// queueSplitIfShared enqueues jobs, and the split when store shares rows
// of retired stores with another store: those rows are the split's (a run
// going on runs once more).
func queueSplitIfShared(ctx context.Context, q *db.Queries, store int64, jobs []NewJob) error {
	if split, err := q.StoreSharesRetired(ctx, store); err != nil {
		return err
	} else if split {
		j := SplitJob()
		j.RequeueIfRunning = true
		jobs = append(jobs, j)
	}
	_, err := enqueueJobs(ctx, q, jobs, true)
	return err
}

// Separation is the record of a store switch and its separation.
type Separation struct {
	ID, Account int64
	// From is the group store the account left, To its own store.
	From, To    int64
	AccountName string
	// OwnerName is the account's owner's name ("" without an owner; set
	// by OpenSeparations).
	OwnerName  string
	Group      *int64
	GroupName  string
	Reason     string
	StartedAt  time.Time
	FinishedAt *time.Time
	// Counters of the separation job.
	Examined, Moves, Copies, Skipped int64
}

// SeparationOf returns the record of the switch to store `to`.
func (s *Store) SeparationOf(ctx context.Context, to int64) (*Separation, error) {
	r, err := s.q.SeparationOf(ctx, to)
	if isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &Separation{ID: r.ID, Account: r.AccountID, From: r.FromStore, To: r.ToStore, Group: r.GroupID, Reason: r.Reason,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		Examined: r.RowsExamined, Moves: r.Moves, Copies: r.Copies, Skipped: r.Skipped}, nil
}

// OpenSeparations returns the separations still running, oldest first.
func (s *Store) OpenSeparations(ctx context.Context) ([]Separation, error) {
	rows, err := s.q.OpenSeparations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Separation, len(rows))
	for i, r := range rows {
		out[i] = Separation{ID: r.ID, Account: r.AccountID, From: r.FromStore, To: r.ToStore, AccountName: r.Account, Group: r.GroupID, GroupName: r.GroupName,
			OwnerName: r.Owner, Reason: r.Reason, StartedAt: r.StartedAt, Examined: r.RowsExamined, Moves: r.Moves, Copies: r.Copies, Skipped: r.Skipped}
	}
	return out, nil
}

// SeparationCounts are what one batch of a separation examined and
// skipped. Moves and copies are counted in each row's transaction.
type SeparationCounts struct {
	Examined, Skipped int64
}

// AddSeparationProgress adds a batch's counts to a separation.
func (s *Store) AddSeparationProgress(ctx context.Context, id int64, c SeparationCounts) error {
	return s.q.AddSeparation(ctx, db.AddSeparationParams{ID: id, Examined: c.Examined, Skipped: c.Skipped})
}

// FinishSeparation ends the separation of the switch to store `to` once
// that store shares no row with another store: it sets finished_at and
// writes the account.storage_separate entry with "phase": "end" and the
// counters, in one transaction. It returns false (and changes nothing)
// while the store still shares a row, or when the separation had ended
// already.
func (s *Store) FinishSeparation(ctx context.Context, to int64) (bool, error) {
	done := false
	err := s.inTx(ctx, func(q *db.Queries) error {
		done = false
		shares, err := q.StoreShares(ctx, to)
		if err != nil || shares {
			return err
		}
		sep, err := q.SeparationOf(ctx, to)
		if err != nil {
			return err
		}
		n, err := q.FinishSeparation(ctx, sep.ID)
		if err != nil || n == 0 {
			return err
		}
		name := ""
		if info, err := q.AccountStoreInfo(ctx, sep.AccountID); err == nil {
			name = info.Name
		} else if !isNoRows(err) {
			return err
		}
		e := TargetedEntry(ActorCLI, "account.storage_separate")
		e.SetTarget(TargetAccount, strconv.FormatInt(sep.AccountID, 10), name)
		e.Detail("by", JobStoreSeparate)
		e.Detail("phase", "end")
		e.Detail("reason", sep.Reason)
		e.Detail("from_store", sep.FromStore)
		e.Detail("to_store", sep.ToStore)
		e.Detail("rows_examined", sep.RowsExamined)
		e.Detail("moves", sep.Moves)
		e.Detail("copies", sep.Copies)
		e.Detail("skipped", sep.Skipped)
		if sep.GroupID != nil {
			g := *sep.GroupID
			e.GroupID = &g
		} else {
			e.NoGroup = true
		}
		if err := insertAudit(ctx, q, e, nil); err != nil {
			return fmt.Errorf("%w: %w", ErrAuditUnavailable, err)
		}
		done = true
		return nil
	})
	return done, err
}

// AccountStore is an account's message store as a separation sees it.
type AccountStore struct {
	Account int64
	Name    string
	Store   int64
	// Group is set while the account writes into its group's store.
	Group *int64
}

// AccountStoreOf returns an account's store; ErrNotFound for an unknown
// account.
func (s *Store) AccountStoreOf(ctx context.Context, accountID int64) (AccountStore, error) {
	r, err := s.q.AccountStoreInfo(ctx, accountID)
	if isNoRows(err) {
		return AccountStore{}, fmt.Errorf("account %d: %w", accountID, ErrNotFound)
	}
	if err != nil {
		return AccountStore{}, err
	}
	return AccountStore{Account: r.ID, Name: r.Name, Store: r.StoreID, Group: r.StoreGroup}, nil
}

// Holding is a holding of a store: the row it reuses.
type Holding struct {
	Row MessageKey
	// Retired tells that the row's store is retired.
	Retired bool
}

// HoldingsOf returns a store's holdings by hash after the cursor, at most
// limit.
func (s *Store) HoldingsOf(ctx context.Context, storeID int64, afterSHA string, limit int) ([]Holding, error) {
	if afterSHA == "" {
		afterSHA = " "
	}
	rows, err := s.q.SeparationHoldings(ctx, db.SeparationHoldingsParams{StoreID: storeID, AfterSha: afterSHA, RowLimit: clampInt32(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Holding, len(rows))
	for i, r := range rows {
		out[i] = Holding{Row: MessageKey{Store: r.RowStoreID, SHA256: r.Sha256}, Retired: r.Retired}
	}
	return out, nil
}

// StoreShares reports whether a store still shares a row with another
// store: a holding of a row of an active store, or of a row another store
// holds too. While it does, its account cannot leave its group.
func (s *Store) StoreShares(ctx context.Context, storeID int64) (bool, error) {
	return s.q.StoreShares(ctx, storeID)
}

// ErrNotWaiting is returned by ChooseGroupDeduplicate for a group that
// does not wait for its choice.
var ErrNotWaiting = errors.New("the group does not wait for its deduplication choice")

// ChooseGroupDeduplicate makes the choice for a waiting group (#35, part
// 3): one UPDATE sets and fixes the setting while the group waits, so the
// choice is fixed when made, and it waits for an entry into the group
// (and an entry for it). "on" changes nothing else. "off" queues the
// group's store_separate job in the same transaction: it switches every
// account on the group store to a store of its own, retires the group
// store and queues the split. ErrNotWaiting for a group that does not
// wait (SetGroupDeduplicate applies then), ErrUnknownGroup for an unknown
// id. The pending entry (group.deduplicate) gets the setting and
// "waiting": true.
func (s *Store) ChooseGroupDeduplicate(ctx context.Context, id int64, deduplicate bool) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		g, err := q.ChooseWaitingGroup(ctx, db.ChooseWaitingGroupParams{ID: id, Deduplicate: deduplicate})
		if isNoRows(err) {
			if _, err := q.GetGroupByID(ctx, id); isNoRows(err) {
				return ErrUnknownGroup
			} else if err != nil {
				return err
			}
			return ErrNotWaiting
		}
		if err != nil {
			return err
		}
		auditGroup(ctx, g)
		if e := auditFrom(ctx); e != nil {
			e.Detail("waiting", true)
			e.Detail("deduplicate", deduplicate)
		}
		if deduplicate {
			return nil
		}
		_, err = enqueueJobs(ctx, q, []NewJob{SeparateGroupJob(id)}, true)
		return err
	})
}

// ChoiceEstimate is what a "not allowed" choice for a waiting group adds.
type ChoiceEstimate struct {
	// Accounts on the group's store.
	Accounts int64
	// Messages several of those accounts hold, and the copies and bytes
	// the split then writes (per message, the accounts minus one).
	Messages, Copies, Bytes int64
}

// EstimateChoice returns what "off" would copy for a waiting group;
// ErrNotWaiting for a group that does not wait.
func (s *Store) EstimateChoice(ctx context.Context, groupID int64) (ChoiceEstimate, error) {
	g, err := s.GetGroup(ctx, groupID)
	if err != nil {
		return ChoiceEstimate{}, err
	}
	if !g.Waiting() {
		return ChoiceEstimate{}, ErrNotWaiting
	}
	st, err := s.q.GroupStoreOf(ctx, &groupID)
	if isNoRows(err) {
		return ChoiceEstimate{}, nil
	}
	if err != nil {
		return ChoiceEstimate{}, err
	}
	r, err := s.q.ChoiceEstimate(ctx, st.ID)
	if err != nil {
		return ChoiceEstimate{}, err
	}
	return ChoiceEstimate{Accounts: r.Accounts, Messages: r.Messages, Copies: r.Copies, Bytes: r.Bytes}, nil
}

// GroupStore returns the store of a group and whether it is retired;
// ErrNotFound for a group without one.
func (s *Store) GroupStore(ctx context.Context, groupID int64) (id int64, retired bool, err error) {
	r, err := s.q.GroupStoreOf(ctx, &groupID)
	if isNoRows(err) {
		return 0, false, ErrNotFound
	}
	if err != nil {
		return 0, false, err
	}
	return r.ID, r.RetiredAt != nil, nil
}

// AccountsOnStore returns the accounts that write into a store, by id.
func (s *Store) AccountsOnStore(ctx context.Context, storeID int64) ([]int64, error) {
	return s.q.AccountsOnStore(ctx, storeID)
}

// RetireGroupStore retires a group store once no account writes into it,
// and queues the split in the same transaction (a run that is going on
// runs once more). It returns false while an account still writes into
// the store.
func (s *Store) RetireGroupStore(ctx context.Context, storeID int64) (bool, error) {
	retired := false
	err := s.inTx(ctx, func(q *db.Queries) error {
		n, err := q.RetireStore(ctx, storeID)
		if err != nil || n == 0 {
			retired = false
			return err
		}
		retired = true
		j := SplitJob()
		j.RequeueIfRunning = true
		_, err = enqueueJobs(ctx, q, []NewJob{j}, true)
		return err
	})
	return retired, err
}

// WaitingGroup is a group that waits for its deduplication choice.
type WaitingGroup struct {
	ID   int64
	Name string
}

// WaitingGroups returns the groups that wait for their deduplication
// choice (deduplicate NULL), by name.
func (s *Store) WaitingGroups(ctx context.Context) ([]WaitingGroup, error) {
	rows, err := s.q.WaitingGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WaitingGroup, len(rows))
	for i, r := range rows {
		out[i] = WaitingGroup{ID: r.ID, Name: r.Name}
	}
	return out, nil
}

// StoreJobsActive reports whether the split or a separation is queued or
// running: until they end, rows held by several stores are their open
// work rather than a problem (verify).
func (s *Store) StoreJobsActive(ctx context.Context) (bool, error) { return s.q.StoreJobsActive(ctx) }

// RestartStoreJobs queues the split and separation jobs again for
// ./archivum storage split, in one transaction: a queued one (waiting for a
// retry, or between two steps) starts afresh at once with the job's own
// payload, so a walk that ended past a skipped row begins at the first
// row again, with its attempts reset; a done or failed one is queued
// again; a running one runs once more (EnqueueJob). It returns how many
// are queued afterwards.
func (s *Store) RestartStoreJobs(ctx context.Context, jobs []NewJob) (int, error) {
	var n int
	err := s.inTx(ctx, func(q *db.Queries) error {
		for i := range jobs {
			p, err := jobs[i].params(true)
			if err != nil {
				return err
			}
			if _, err := q.RestartQueuedJob(ctx, db.RestartQueuedJobParams{Payload: p.Payload, Kind: p.Kind, Key: p.Key}); err != nil {
				return fmt.Errorf("restart %s job %s: %w", p.Kind, p.Key, err)
			}
		}
		var err error
		n, err = enqueueJobs(ctx, q, jobs, true)
		return err
	})
	return n, err
}

// GroupStoreAccountsOf returns the accounts a user owns, removed ones
// included, that write into their group's store: the accounts a
// separation of the user switches.
func (s *Store) GroupStoreAccountsOf(ctx context.Context, userID int64) ([]*Account, error) {
	all, err := s.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	var out []*Account
	for _, a := range all {
		if a.OwnerID == nil || *a.OwnerID != userID {
			continue
		}
		cur, err := s.AccountStoreOf(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		if cur.Group != nil {
			out = append(out, a)
		}
	}
	return out, nil
}
