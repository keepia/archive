package archive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store"
)

// ErrAttestRunning is returned by Attest while another attestation is
// written.
var ErrAttestRunning = errors.New("an attestation is being written by another process")

// ErrAttestMismatch is returned when the attestation file and the database
// disagree, or the database chain is broken. Nothing is written then.
var ErrAttestMismatch = errors.New("the attestation file and the database disagree")

// AttestResult tells what Attest wrote.
type AttestResult struct {
	Entry attest.Entry
	CatchUp
}

// CatchUp tells what the catch-up before an attestation did.
type CatchUp struct {
	// CaughtUp counts attestations that were in the database but not in
	// the file (a crash between the two writes) and were copied to it.
	CaughtUp int
	// Imported counts attestations that were in the file but not in the
	// database (restored from an older backup) and were added to it.
	Imported int
	// Renumbered counts messages archived after such a restore with a
	// number inside an imported range; they got new numbers.
	Renumbered int64
}

// Attest writes an attestation: it covers the messages archived and the
// deletions recorded since the previous one, is chained to it and signed
// with key: in format 1 with an Ed25519-only key, in format 2 with a
// hybrid one. It is stored in the database and appended to the attestation
// file in dir, with its leaves file. Before, entries the file lacks are
// copied from the database. dir is the attestation directory
// (<data dir>/attest). key must be the current key set (signing.pub in
// dir); an Ed25519-only key is refused after a format 2 attestation.
func Attest(ctx context.Context, st *store.Store, dir string, key *attest.Signer) (AttestResult, error) {
	var res AttestResult
	unlock, ok, err := st.TryLockAttest(ctx)
	if err != nil {
		return res, err
	}
	if !ok {
		return res, ErrAttestRunning
	}
	defer unlock()

	// Only the current key set signs: a retired one is still trusted for
	// the entries it signed, but a signer loaded before a rotation (a
	// running web server) must not go on with it.
	current, err := attest.LoadKeySet(filepath.Join(dir, attest.PublicKeyFile))
	if err != nil {
		return res, err
	}
	if !current.Equal(key.Set()) {
		return res, errors.New("the signing key is not the current key set in " + attest.PublicKeyFile +
			" (was it rotated with attest keygen --rotate?)")
	}
	trusted, err := attest.LoadTrusted(dir)
	if err != nil {
		return res, err
	}
	prev, err := catchUp(ctx, st, dir, trusted, &res.CatchUp)
	if err != nil {
		return res, err
	}
	// The chain checker refuses a format 1 entry after a format 2 one, and
	// the table is append-only: such an entry would break the chain for
	// good. catchUp checked the chain, so a format 2 entry anywhere means
	// the newest one is format 2.
	if prev != nil && prev.V2() && !key.Set().Hybrid() {
		return res, fmt.Errorf("the signing key has no ML-DSA-65 key, but attestation #%d is post-quantum; "+
			"an Ed25519-only attestation after it would break the chain", prev.Seq)
	}

	leaves, err := attest.CreateLeaves(dir)
	if err != nil {
		return res, err
	}
	defer leaves.Abort()
	e := attest.Next(prev)
	err = st.WithAttestSnapshot(ctx, func(snap *store.AttestSnapshot) error {
		// A deleted newest row can make the maximum smaller than where the
		// previous range ended; the range then stays empty.
		e.MessagesUpto = max(e.MessagesAfter, snap.Bounds.MessagesUpto)
		e.DeletionsUpto = max(e.DeletionsAfter, snap.Bounds.DeletionsUpto)
		e.Total = snap.Bounds.Total
		e.Time = time.Now()
		if err := snap.Messages(ctx, e.MessagesAfter, e.MessagesUpto, leaves.Message); err != nil {
			return err
		}
		if err := snap.Deletions(ctx, e.DeletionsAfter, e.DeletionsUpto, leaves.Deletion); err != nil {
			return err
		}
		sum, messages, deletions, err := leaves.Finish()
		if err != nil {
			return err
		}
		e.Leaves, e.MessagesCount, e.DeletionsCount = sum, messages, deletions
		if err := e.Sign(key); err != nil {
			return err
		}
		return snap.Insert(ctx, &e)
	})
	if err != nil {
		return res, err
	}
	// From here on, a failure leaves the database one entry ahead; the
	// next run copies it to the file.
	res.Entry = e
	if err := leaves.Commit(e.Seq); err != nil {
		return res, err
	}
	return res, attest.AppendFile(filepath.Join(dir, attest.ChainFile), &e)
}

// CatchUpAttestations runs the catch-up of Attest alone: serve calls it
// at start, before anything archives, so that after a restore new
// messages are numbered past the imported ranges.
func CatchUpAttestations(ctx context.Context, st *store.Store, dir string) (CatchUp, error) {
	var res CatchUp
	unlock, ok, err := st.TryLockAttest(ctx)
	if err != nil {
		return res, err
	}
	if !ok {
		return res, ErrAttestRunning
	}
	defer unlock()
	trusted, err := attest.LoadTrusted(dir)
	if err != nil {
		return res, err
	}
	_, err = catchUp(ctx, st, dir, trusted, &res)
	return res, err
}

// catchUpBetweenPasses, when set (tests only), runs between the two
// passes of catchUp.
var catchUpBetweenPasses func()

// catchUp checks the database chain and compares the attestation file
// with it. Entries only in the database are appended to the file, with a
// leaves file rebuilt from the database. Entries only in the file (after a
// restore) are checked and imported into the database. Any other
// difference is an ErrAttestMismatch, and nothing is written. It returns
// the newest entry as both sides now have it (nil for none) and records
// what it did in res.
//
// It reads both chains a page or a line at a time, in two passes, so its
// memory does not grow with the chain. Pass 1 checks the database chain,
// compares the file with it entry by entry, checks the longer side's tail
// as the chain's continuation and keeps that tail's digests (Entry.Digest,
// 32 bytes each). Pass 2 reads the tail again and writes it, but only
// entries whose digest is the one pass 1 checked: the file is a plain file
// that a restore or a sync can change between the passes.
func catchUp(ctx context.Context, st *store.Store, dir string, trusted attest.Keys, res *CatchUp) (*attest.Entry, error) {
	if err := attest.RemoveStaleLeaves(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, attest.ChainFile)
	p, err := catchUpPass1(ctx, st, path, trusted)
	if err != nil {
		return nil, err
	}
	if catchUpBetweenPasses != nil {
		catchUpBetweenPasses()
	}
	switch {
	case p.fileN > p.dbN:
		if err := importFromFile(ctx, st, dir, p, res); err != nil {
			return nil, err
		}
	case p.dbN > p.fileN:
		if err := copyToFile(ctx, st, dir, p, res); err != nil {
			return nil, err
		}
	}
	if p.dbN == 0 && p.fileN == 0 {
		return nil, nil
	}
	return &p.last, nil
}

// catchUpCheck is what pass 1 of catchUp found.
type catchUpCheck struct {
	dbN, fileN int64      // entries in the database and in the file
	dbLast     int64      // the seq of the newest database entry
	tail       [][32]byte // digests of the longer side's entries beyond the shorter one
	last       attest.Entry
}

// catchUpPass1 reads the database pages and the file lines in lockstep.
// Each database entry goes to the chain checker and is compared with the
// file's entry of the same place; then the file's entries beyond the
// database continue the same checker. Nothing is written.
func catchUpPass1(ctx context.Context, st *store.Store, path string, trusted attest.Keys) (*catchUpCheck, error) {
	f, err := attest.OpenFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAttestMismatch, err)
	}
	defer func() { _ = f.Close() }()
	p := &catchUpCheck{}
	checker := attest.NewChainChecker(trusted)
	fileDone := false
	err = st.EachAttestation(ctx, 0, store.NoUpperSeq, func(e *attest.Entry) error {
		if err := checker.Check(e); err != nil {
			return fmt.Errorf("%w: database chain: %w", ErrAttestMismatch, err)
		}
		p.dbN++
		p.dbLast = e.Seq
		p.last = *e
		if !fileDone {
			fe, ok, err := f.Next()
			switch {
			case err != nil:
				return fmt.Errorf("%w: %w", ErrAttestMismatch, err)
			case !ok:
				fileDone = true
			case !fe.Same(e):
				return fmt.Errorf("%w: attestation #%d differs between %s and the database", ErrAttestMismatch, e.Seq, path)
			default:
				p.fileN++
				return nil
			}
		}
		p.tail = append(p.tail, e.Digest())
		return nil
	})
	if err != nil {
		return nil, err
	}
	for !fileDone {
		fe, ok, err := f.Next()
		switch {
		case err != nil:
			return nil, fmt.Errorf("%w: %w", ErrAttestMismatch, err)
		case !ok:
			fileDone = true
			continue
		}
		if err := checker.Check(&fe); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrAttestMismatch, path, err)
		}
		p.fileN++
		p.last = fe
		p.tail = append(p.tail, fe.Digest())
	}
	return p, nil
}

// changedBetweenPasses is the error of pass 2 for an entry that is not
// the one pass 1 checked.
func changedBetweenPasses(seq int64, where string) error {
	return fmt.Errorf("%w: attestation #%d in %s changed during the catch-up", ErrAttestMismatch, seq, where)
}

// copyToFile appends the database entries the file lacks, read again up
// to pass 1's newest, each with a leaves file rebuilt from the database.
// Each entry must be the one pass 1 checked; at the first that is not,
// nothing more is written.
func copyToFile(ctx context.Context, st *store.Store, dir string, p *catchUpCheck, res *CatchUp) error {
	path := filepath.Join(dir, attest.ChainFile)
	i := 0
	err := st.EachAttestation(ctx, p.fileN, p.dbLast, func(e *attest.Entry) error {
		if i >= len(p.tail) || e.Digest() != p.tail[i] {
			return changedBetweenPasses(e.Seq, "the database")
		}
		i++
		if err := rebuildLeaves(ctx, st, dir, e); err != nil {
			return err
		}
		if err := attest.AppendFile(path, e); err != nil {
			return err
		}
		res.CaughtUp++
		return nil
	})
	if err == nil && i != len(p.tail) {
		err = fmt.Errorf("%w: the database lost attestations during the catch-up", ErrAttestMismatch)
	}
	return err
}

// importFromFile imports the file's entries beyond the database, read
// again. Each must be the one pass 1 checked (which continued the chain
// with trusted signatures) and have its leaves file; otherwise nothing is
// imported. It holds these entries, about 7.8 kB each in format 2.
func importFromFile(ctx context.Context, st *store.Store, dir string, p *catchUpCheck, res *CatchUp) error {
	path := filepath.Join(dir, attest.ChainFile)
	f, err := attest.OpenFile(path)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAttestMismatch, err)
	}
	defer func() { _ = f.Close() }()
	entries := make([]attest.Entry, 0, len(p.tail))
	for n := int64(0); n < p.fileN; n++ {
		e, ok, err := f.Next()
		switch {
		case err != nil:
			return fmt.Errorf("%w: %w", ErrAttestMismatch, err)
		case !ok:
			return fmt.Errorf("%w: %s became shorter during the catch-up", ErrAttestMismatch, path)
		case n < p.dbN:
			continue // in the database already
		case e.Digest() != p.tail[n-p.dbN]:
			return changedBetweenPasses(e.Seq, path)
		}
		entries = append(entries, e)
	}
	listed := map[int64]string{}
	for i := range entries {
		l, err := readLeaves(dir, &entries[i])
		if err != nil {
			return fmt.Errorf("%w: cannot import attestation #%d from %s: %w", ErrAttestMismatch, entries[i].Seq, path, err)
		}
		for _, m := range l.Messages {
			listed[m.Seq] = m.SHA256
		}
	}
	n, err := st.ImportAttestations(ctx, entries, listed)
	if err != nil {
		return err
	}
	res.Imported, res.Renumbered = len(entries), n
	return nil
}

// rebuildLeaves writes the leaves file of e from the database. It fails
// with ErrAttestMismatch if the result does not match e's digest.
func rebuildLeaves(ctx context.Context, st *store.Store, dir string, e *attest.Entry) error {
	leaves, err := attest.CreateLeaves(dir)
	if err != nil {
		return err
	}
	defer leaves.Abort()
	if err := st.RebuildLeaves(ctx, e, leaves.LeavesWriter); err != nil {
		return err
	}
	sum, _, _, err := leaves.Finish()
	if err != nil {
		return err
	}
	if sum != e.Leaves {
		return fmt.Errorf("%w: the leaves of attestation #%d cannot be rebuilt from the database "+
			"(were messages removed?)", ErrAttestMismatch, e.Seq)
	}
	return leaves.Commit(e.Seq)
}

// Attester writes attestations on a schedule, for the web server.
type Attester struct {
	Store *store.Store
	Dir   string // attestation directory
	// KeyFile is the signing key. It is read for each attestation, so a
	// rotation (attest keygen --rotate) takes effect without a restart.
	KeyFile string
	// Interval: an attestation is written when the newest one is at least
	// this old, or there is none.
	Interval time.Duration
	// CheckEvery is how often that is checked (default ten minutes).
	CheckEvery time.Duration
	Logger     *slog.Logger
}

// Run checks at once and then every CheckEvery until ctx ends.
func (a *Attester) Run(ctx context.Context) {
	every := a.CheckEvery
	if every <= 0 {
		every = 10 * time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := a.RunOnce(ctx); err != nil && ctx.Err() == nil {
			a.Logger.Error("attestation failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunOnce writes an attestation if one is due.
func (a *Attester) RunOnce(ctx context.Context) error {
	last, err := a.Store.LastAttestationSummary(ctx)
	if err != nil {
		return err
	}
	if last != nil && time.Since(last.Time) < a.Interval {
		return nil
	}
	key, err := attest.LoadSigner(a.KeyFile, a.Dir)
	if err != nil {
		return err
	}
	res, err := Attest(ctx, a.Store, a.Dir, key)
	if errors.Is(err, ErrAttestRunning) {
		a.Logger.Debug("attestation skipped", "reason", err)
		return nil
	}
	logCatchUp(a.Logger, res.CatchUp)
	if err != nil {
		return err
	}
	a.Logger.Info("attestation written", "seq", res.Entry.Seq, "messages", res.Entry.MessagesCount,
		"deletions", res.Entry.DeletionsCount, "total", res.Entry.Total)
	return nil
}

// logCatchUp logs what a catch-up did, if anything.
func logCatchUp(log *slog.Logger, c CatchUp) {
	if c.CaughtUp > 0 {
		log.Info("copied attestations from the database to the file", "count", c.CaughtUp)
	}
	if c.Imported > 0 {
		log.Warn("imported attestations from the file into the database (restored from an older backup?); "+
			"run verify to see which messages the restore lost",
			"count", c.Imported, "renumbered_messages", c.Renumbered)
	}
}

// CatchUpAtStart runs CatchUpAttestations for serve and logs the outcome.
// It never fails serve.
func CatchUpAtStart(ctx context.Context, st *store.Store, dir string, log *slog.Logger) {
	res, err := CatchUpAttestations(ctx, st, dir)
	logCatchUp(log, res)
	switch {
	case errors.Is(err, ErrAttestRunning):
	case err != nil:
		log.Error("attestation catch-up failed", "err", err)
	}
}
