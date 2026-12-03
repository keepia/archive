package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store/db"
)

// attestPageSize is how many leaves are read per query.
const attestPageSize = 10_000

// attestLockTimeout bounds how long an attestation waits for the fence,
// that is for the sync batches and received messages in progress.
const attestLockTimeout = "30s"

// attestChainPage is how many attestations a page of the chain holds: a
// format 2 row is about 7.8 kB, so a page is about 2 MB. A variable, so
// that tests can page a short chain.
var attestChainPage int32 = 256

// NoUpperSeq is the upto of EachAttestation for the whole chain.
const NoUpperSeq = math.MaxInt64

// EachAttestation calls fn for every attestation with after < seq <= upto,
// in seq order, a page at a time: memory does not grow with the chain.
// The table is append-only, so a page cannot change under the reader; an
// attestation added meanwhile appears at the end, unless upto excludes it.
// fn must not keep the entry.
func (s *Store) EachAttestation(ctx context.Context, after, upto int64, fn func(*attest.Entry) error) error {
	return eachAttestation(ctx, s.q, after, upto, fn)
}

func eachAttestation(ctx context.Context, q *db.Queries, after, upto int64, fn func(*attest.Entry) error) error {
	for {
		rows, err := q.AttestationsPage(ctx, db.AttestationsPageParams{After: after, Upto: upto, PageSize: attestChainPage})
		if err != nil {
			return err
		}
		for i := range rows {
			e := entryFromRow(&rows[i])
			if err := fn(&e); err != nil {
				return err
			}
			after = rows[i].Seq
		}
		if len(rows) < int(attestChainPage) {
			return nil
		}
	}
}

// AttestationSummary is what status and the schedule need of the newest
// attestation.
type AttestationSummary struct {
	Seq   int64
	Time  time.Time // UTC
	Total int64
}

// LastAttestationSummary returns the newest attestation's summary, or nil
// if there is none. It reads only columns that exist before migration
// 00046, so status works while migrations are pending.
func (s *Store) LastAttestationSummary(ctx context.Context) (*AttestationSummary, error) {
	r, err := s.q.LastAttestationSummary(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &AttestationSummary{Seq: r.Seq, Time: r.CreatedAt.UTC(), Total: r.Total}, nil
}

// CountAttestations returns the length of the chain.
func (s *Store) CountAttestations(ctx context.Context) (int64, error) {
	return s.q.CountAttestations(ctx)
}

func entryFromRow(r *db.Attestation) attest.Entry {
	return attest.Entry{
		Format: int(r.Format), Alg: deref(r.Alg),
		Seq: r.Seq, Time: r.CreatedAt.UTC(),
		MessagesAfter: r.MessagesAfter, MessagesUpto: r.MessagesUpto, MessagesCount: r.MessagesCount,
		DeletionsAfter: r.DeletionsAfter, DeletionsUpto: r.DeletionsUpto, DeletionsCount: r.DeletionsCount,
		Total: r.Total, Leaves: r.LeavesSha256, Prev: r.PrevHash, Key: r.PublicKey, PQKey: deref(r.PqPublicKey),
		Hash: r.Hash, Sig: r.Signature, PQSig: deref(r.PqSignature),
	}
}

// AttestBounds is where the snapshot of an attestation ends.
type AttestBounds struct {
	MessagesUpto  int64 // highest messages.seq, 0 if none
	DeletionsUpto int64 // highest message_deletions.id, 0 if none
	Total         int64 // number of messages
}

// AttestSnapshot is a repeatable read transaction whose snapshot no
// writer was in progress for: every message with seq <= Bounds.MessagesUpto
// is in it, and none can be added later.
type AttestSnapshot struct {
	Bounds AttestBounds
	q      *db.Queries
}

// WithAttestSnapshot runs fn in an AttestSnapshot and commits if fn
// succeeds. It takes the fence exclusively on a dedicated connection,
// which waits for running writers (at most attestLockTimeout) and makes
// new ones wait; starts the transaction, whose first query takes the
// snapshot; and releases the fence at once. Writers wait only that long.
// The caller holds the attestation writer lock.
func (s *Store) WithAttestSnapshot(ctx context.Context, fn func(*AttestSnapshot) error) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			// Closing the connection releases the fence and ends the
			// transaction, whatever state they are in.
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
		conn.Release()
	}()
	if _, err := conn.Exec(ctx, "SET lock_timeout = '"+attestLockTimeout+"'"); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1, 0)", attestFenceClass); err != nil {
		return fmt.Errorf("wait for the attestation fence: %w", err)
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	b, err := q.AttestBounds(ctx)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_unlock($1, 0)", attestFenceClass); err != nil {
		return err
	}
	if err := fn(&AttestSnapshot{Bounds: AttestBounds(b), q: q}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "RESET lock_timeout"); err != nil {
		return err
	}
	ok = true
	return nil
}

// Messages calls fn for every message with after < seq <= upto, in seq
// order.
func (a *AttestSnapshot) Messages(ctx context.Context, after, upto int64, fn func(seq int64, sha256 string) error) error {
	for {
		rows, err := a.q.ListAttestMessages(ctx, db.ListAttestMessagesParams{After: after, Upto: upto, PageSize: attestPageSize})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := fn(r.Seq, r.Sha256); err != nil {
				return err
			}
			after = r.Seq
		}
		if len(rows) < attestPageSize {
			return nil
		}
	}
}

// Deletions calls fn for every deletion with after < id <= upto, in id
// order.
func (a *AttestSnapshot) Deletions(ctx context.Context, after, upto int64, fn func(attest.Deletion) error) error {
	return listDeletions(ctx, a.q, after, upto, fn)
}

// Insert adds an attestation to the chain.
func (a *AttestSnapshot) Insert(ctx context.Context, e *attest.Entry) error {
	return a.q.InsertAttestation(ctx, db.InsertAttestationParams{
		Seq: e.Seq, CreatedAt: e.Time,
		MessagesAfter: e.MessagesAfter, MessagesUpto: e.MessagesUpto, MessagesCount: e.MessagesCount,
		DeletionsAfter: e.DeletionsAfter, DeletionsUpto: e.DeletionsUpto, DeletionsCount: e.DeletionsCount,
		Total: e.Total, LeavesSha256: e.Leaves, PrevHash: e.Prev, PublicKey: e.Key, Hash: e.Hash, Signature: e.Sig,
		Format: int16(e.Format), //nolint:gosec // 1 or 2; the table's CHECK refuses anything else
		Alg:    nonEmpty(e.Alg), PqPublicKey: nonEmpty(e.PQKey), PqSignature: nonEmpty(e.PQSig),
	})
}

func listDeletions(ctx context.Context, q *db.Queries, after, upto int64, fn func(attest.Deletion) error) error {
	for {
		rows, err := q.ListAttestDeletions(ctx, db.ListAttestDeletionsParams{After: after, Upto: upto, PageSize: attestPageSize})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := fn(attest.Deletion{ID: r.ID, MessageSeq: r.MessageSeq, SHA256: r.Sha256, Reason: r.Reason}); err != nil {
				return err
			}
			after = r.ID
		}
		if len(rows) < attestPageSize {
			return nil
		}
	}
}

// RebuildLeaves writes the leaves of attestation e as today's database
// has them: the messages of its range still present plus those deleted
// after it, then the deletions of its range. If nothing was removed or
// changed since, the result is the same bytes as when e was written. It
// reads in one repeatable read transaction, so a concurrent deletion does
// not show up half.
func (s *Store) RebuildLeaves(ctx context.Context, e *attest.Entry, w *attest.LeavesWriter) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	cursor := e.MessagesAfter
	for {
		rows, err := q.ListAttestedRange(ctx, db.ListAttestedRangeParams{
			After: e.MessagesAfter, Upto: e.MessagesUpto, Cursor: cursor,
			DeletionsUpto: e.DeletionsUpto, PageSize: attestPageSize,
		})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := w.Message(r.Seq, r.Sha256); err != nil {
				return err
			}
			cursor = r.Seq
		}
		if len(rows) < attestPageSize {
			break
		}
	}
	if err := listDeletions(ctx, q, e.DeletionsAfter, e.DeletionsUpto, w.Deletion); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CountDeletionsAfter counts the deletions with an id above after, those
// no attestation covers yet.
func (s *Store) CountDeletionsAfter(ctx context.Context, after int64) (int64, error) {
	return s.q.CountDeletionsAfter(ctx, after)
}

// ImportAttestations adds attestations that only the attestation file has,
// after the database was restored from a backup older than the file.
// entries continue the database chain and were checked by the caller;
// listed holds every message their leaves files list, seq to SHA-256.
//
// With the fence held exclusively, so that no writer draws a number
// meanwhile, it inserts the entries and advances the sequences of
// messages.seq and message_deletions.id beyond the imported ranges: the
// restored sequences stand at the dump's values, and new messages would
// otherwise get numbers inside ranges that are already attested. Rows that
// were archived after the restore with a number inside an imported range,
// but are not what the leaves list there, get new numbers past the ranges,
// so the next attestation covers them. It returns how many rows it
// renumbered.
func (s *Store) ImportAttestations(ctx context.Context, entries []attest.Entry, listed map[int64]string) (int64, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
		conn.Release()
	}()
	if _, err := conn.Exec(ctx, "SET lock_timeout = '"+attestLockTimeout+"'"); err != nil {
		return 0, err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1, 0)", attestFenceClass); err != nil {
		return 0, fmt.Errorf("wait for the attestation fence: %w", err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	q := s.q.WithTx(tx)
	snap := &AttestSnapshot{q: q}
	for i := range entries {
		if err := snap.Insert(ctx, &entries[i]); err != nil {
			return 0, err
		}
	}
	last := entries[len(entries)-1]
	if err := q.AdvanceMessageSeq(ctx, last.MessagesUpto); err != nil {
		return 0, err
	}
	if err := q.AdvanceDeletionID(ctx, last.DeletionsUpto); err != nil {
		return 0, err
	}
	rows, err := q.ListMessagesInSeqRange(ctx, db.ListMessagesInSeqRangeParams{After: entries[0].MessagesAfter, Upto: last.MessagesUpto})
	if err != nil {
		return 0, err
	}
	var move []int64
	for _, r := range rows {
		if listed[r.Seq] != r.Sha256 {
			move = append(move, r.Seq)
		}
	}
	var moved int64
	if len(move) > 0 {
		if moved, err = q.RenumberMessages(ctx, move); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1, 0)", attestFenceClass); err != nil {
		return 0, err
	}
	if _, err := conn.Exec(ctx, "RESET lock_timeout"); err != nil {
		return 0, err
	}
	ok = true
	return moved, nil
}
