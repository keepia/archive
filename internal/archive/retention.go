package archive

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/store"
)

// ErrDeletionRunning is returned while another process executes a run.
var ErrDeletionRunning = errors.New("another process executes a deletion run")

// ErrBlobsBusy is returned when the blob lock stayed busy (a sync or import
// writing files) for the whole lock timeout.
var ErrBlobsBusy = errors.New("syncs or imports kept writing files; try again later")

// DefaultDeletionBatch is how many candidates one transaction deletes.
const DefaultDeletionBatch = 500

// DeletionOptions configures ExecuteDeletionRun.
type DeletionOptions struct {
	// Grace is how long the files outlive their rows.
	Grace time.Duration
	// LockTimeout is how long each batch waits for the blob lock (default
	// 10 minutes; a long first sync holds it shared).
	LockTimeout time.Duration
	BatchSize   int
	// Audit returns the audit entry of a batch ("retention.batch") or of
	// the end of the run ("retention.finish"); nil writes none.
	Audit    func(action string) *store.AuditEntry
	Progress func(deleted, kept int)
	Logger   *slog.Logger
}

// ExecuteDeletionRun executes a confirmed run, or resumes an interrupted
// one: in batches, each under the exclusive blob lock and in one
// transaction, it deletes the candidates that are still deletable and
// keeps the others (a rule removed, a hold added or a new location since
// the preview). The run lock, the blob lock and the batches share one
// connection (store.DeletionSession), so writers waiting for the blob lock
// can never take the connection a batch needs. A done run is returned as
// it is.
func ExecuteDeletionRun(ctx context.Context, st *store.Store, runID int64, opts DeletionOptions) (*store.DeletionRun, error) {
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultDeletionBatch
	}
	if opts.LockTimeout <= 0 {
		opts.LockTimeout = 10 * time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	// All locks and the batches on one connection (store.DeletionSession):
	// while the blob lock is held, waiting writers may hold every other
	// connection of the pool. The reads on the pool (st) run without the
	// blob lock, when the writers can go on and give theirs back.
	sess, ok, err := st.StartDeletionSession(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrDeletionRunning
	}
	defer sess.Close(ctx)
	run, err := st.DeletionRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	switch run.State {
	case store.RunDone:
		return run, nil
	case store.RunConfirmed:
	default:
		return nil, errors.Join(store.ErrRunState, errors.New("run "+run.State+": only a confirmed run is executed"))
	}
	// Holds added since the preview: their matches are stored for the
	// hold's number and mark, and for the database trigger. What a batch
	// deletes does not depend on them (store.DeleteBatch).
	if _, err := st.MatchLegalHolds(ctx); err != nil {
		return nil, err
	}
	deleted, kept := run.Deleted, run.Kept
	var after store.MessageKey
	for {
		shas, err := st.PendingCandidates(ctx, runID, after, opts.BatchSize)
		if err != nil {
			return nil, err
		}
		if len(shas) == 0 {
			break
		}
		ok, err := waitLock(ctx, opts.LockTimeout, func() (bool, error) { return sess.TryLockBlobs(ctx) })
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrBlobsBusy
		}
		bctx := ctx
		if opts.Audit != nil {
			bctx = store.WithAudit(ctx, opts.Audit("retention.batch"))
		}
		d, k, err := sess.Batch(bctx, runID, shas, opts.Grace)
		if uerr := sess.UnlockBlobs(ctx); uerr != nil && err == nil {
			return nil, uerr
		}
		if err != nil {
			return nil, err
		}
		deleted, kept = deleted+d, kept+k
		opts.Logger.Info("deletion batch", "run", runID, "deleted", d, "kept", k)
		if opts.Progress != nil {
			opts.Progress(deleted, kept)
		}
		after = shas[len(shas)-1]
	}
	fctx := ctx
	if opts.Audit != nil {
		fctx = store.WithAudit(ctx, opts.Audit("retention.finish"))
	}
	if err := sess.Finish(fctx, runID); err != nil {
		return nil, err
	}
	return st.DeletionRun(ctx, runID)
}

// waitBlobLock takes the blob lock exclusively, retrying every second for
// up to timeout. It returns a nil unlock when the lock stayed busy. The
// lock is held on a pool connection of its own, so only verify uses it: it
// runs in a process without blob writers, which could otherwise hold every
// other connection while they wait for the lock.
func waitBlobLock(ctx context.Context, st *store.Store, timeout time.Duration) (func(), error) {
	var unlock func()
	ok, err := waitLock(ctx, timeout, func() (bool, error) {
		u, ok, err := st.TryLockBlobs(ctx)
		unlock = u
		return ok, err
	})
	if err != nil || !ok {
		return nil, err
	}
	return unlock, nil
}

// waitLock calls try every second until it takes its lock, for up to
// timeout. It returns false when the lock stayed busy.
func waitLock(ctx context.Context, timeout time.Duration, try func() (bool, error)) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		ok, err := try()
		if err != nil || ok {
			return ok, err
		}
		wait := min(time.Second, time.Until(deadline))
		if wait <= 0 {
			return false, nil
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// SweepOptions configures SweepBlobs.
type SweepOptions struct {
	LockTimeout time.Duration // default 1 minute
	// Audit returns the "retention.sweep" entry, written when files were
	// removed; nil writes none.
	Audit  func() *store.AuditEntry
	Logger *slog.Logger
}

// sweepPage is how many due removals are read at a time.
const sweepPage = 1000

// SweepBlobs removes the files of deleted messages whose grace period has
// ended, under the exclusive blob lock. A file whose message was archived
// again stays. Without due removals it takes no lock, so syncs and SMTP
// deliveries never wait for nothing. The lock and every query under it
// share one connection (store.BlobSession): while the blob lock is held,
// waiting writers may hold every other connection of the pool.
func SweepBlobs(ctx context.Context, st *store.Store, blobs *blobstore.Store, opts SweepOptions) (int, error) {
	if opts.LockTimeout <= 0 {
		opts.LockTimeout = time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	due, err := st.BlobRemovalDue(ctx)
	if err != nil || !due {
		return 0, err
	}
	// Each try takes a session and gives it back when the lock is busy: a
	// connection kept between tries would count against the pool like a
	// writer waiting for the lock (#178).
	var locked *store.BlobSession
	ok, err := waitLock(ctx, opts.LockTimeout, func() (bool, error) {
		sess, err := st.StartBlobSession(ctx)
		if err != nil {
			return false, err
		}
		ok, err := sess.TryLockBlobs(ctx)
		if err != nil || !ok {
			sess.Close(ctx)
			return false, err
		}
		locked = sess
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrBlobsBusy
	}
	defer locked.Close(ctx)
	removed, err := sweepLocked(ctx, locked, blobs, opts)
	if uerr := locked.UnlockBlobs(ctx); uerr != nil && err == nil {
		return removed, uerr
	}
	return removed, err
}

// sweepLocked is the part of SweepBlobs under the blob lock. It gets only
// the session, not the store, so that every query here runs on the
// session's connection.
func sweepLocked(ctx context.Context, sess *store.BlobSession, blobs *blobstore.Store, opts SweepOptions) (int, error) {
	removed := 0
	var afterDue time.Time
	var after store.MessageKey
	for {
		rows, err := sess.DueBlobRemovals(ctx, afterDue, after, sweepPage)
		if err != nil {
			return removed, err
		}
		if len(rows) == 0 {
			break
		}
		keys := make([]store.MessageKey, 0, len(rows))
		for _, r := range rows {
			// Only this store's copy: another store's copy of the same
			// bytes has its own row and file (#35).
			if !r.Archived {
				if err := blobs.RemoveIn(r.Store, r.SHA256); err != nil {
					return removed, err
				}
				removed++
			}
			keys = append(keys, store.MessageKey{Store: r.Store, SHA256: r.SHA256})
		}
		// A crash before this only removes again.
		if _, err := sess.DoneBlobRemovals(ctx, keys); err != nil {
			return removed, err
		}
		last := rows[len(rows)-1]
		afterDue, after = last.DueAt, store.MessageKey{Store: last.Store, SHA256: last.SHA256}
	}
	if removed > 0 {
		opts.Logger.Info("files of deleted messages removed", "files", removed)
		if opts.Audit != nil {
			e := opts.Audit()
			e.Detail("files", removed)
			if err := sess.Audit(ctx, *e); err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

// Retention is the retention job of the web server: it resumes a
// confirmed deletion run (interrupted, or confirmed in the web UI), then a
// confirmed account purge, and sweeps the files whose grace period ended,
// at start, every CheckEvery, and when woken.
type Retention struct {
	Store      *store.Store
	Blobs      *blobstore.Store
	Grace      time.Duration
	CheckEvery time.Duration // default one hour
	Logger     *slog.Logger

	once sync.Once
	wake chan struct{}
}

func (r *Retention) init() {
	r.once.Do(func() { r.wake = make(chan struct{}, 1) })
}

// Wake makes Run check at once, for a run confirmed meanwhile.
func (r *Retention) Wake() {
	r.init()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run checks until ctx ends.
func (r *Retention) Run(ctx context.Context) {
	r.init()
	every := r.CheckEvery
	if every <= 0 {
		every = time.Hour
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		r.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.wake:
		}
	}
}

// RunOnce executes a confirmed run, if any, then a confirmed purge, then
// sweeps. Errors are logged; the next check retries.
func (r *Retention) RunOnce(ctx context.Context) {
	log := r.Logger
	if log == nil {
		log = slog.Default()
	}
	if id, err := r.Store.OpenDeletionRun(ctx); err != nil {
		log.Error("retention check failed", "err", err)
	} else if id != 0 {
		run, err := r.Store.DeletionRun(ctx, id)
		if err == nil && run.State == store.RunConfirmed {
			// A deletion run works on the whole instance: no group (#470).
			audit := func(action string) *store.AuditEntry {
				e := store.InstanceEntry(store.ActorCLI, action)
				e.Detail("by", "web server")
				return e
			}
			run, err = ExecuteDeletionRun(ctx, r.Store, id, DeletionOptions{Grace: r.Grace, Audit: audit, Logger: log})
			switch {
			case errors.Is(err, ErrDeletionRunning):
				log.Debug("deletion run executed elsewhere", "run", id)
			case err != nil && ctx.Err() == nil:
				log.Error("deletion run failed; it resumes at the next check", "run", id, "err", err)
			case err == nil:
				log.Info("deletion run done", "run", id, "deleted", run.Deleted, "kept", run.Kept)
			}
		} else if err != nil {
			log.Error("retention check failed", "err", err)
		}
	}
	r.resumePurge(ctx, log)
	audit := func() *store.AuditEntry {
		e := store.InstanceEntry(store.ActorCLI, "retention.sweep")
		e.Detail("by", "web server")
		return e
	}
	if _, err := SweepBlobs(ctx, r.Store, r.Blobs, SweepOptions{Audit: audit, Logger: log}); err != nil && ctx.Err() == nil {
		if errors.Is(err, ErrBlobsBusy) {
			log.Info("file sweep postponed: syncs kept writing files")
		} else {
			log.Error("file sweep failed", "err", err)
		}
	}
}

// resumePurge executes a confirmed account purge, if there is one.
func (r *Retention) resumePurge(ctx context.Context, log *slog.Logger) {
	p, err := r.Store.OpenAccountPurge(ctx)
	if err != nil {
		log.Error("purge check failed", "err", err)
		return
	}
	if p == nil {
		return
	}
	audit := func(action string) *store.AuditEntry {
		e := store.TargetedEntry(store.ActorCLI, action)
		e.Detail("by", "web server")
		e.SetTarget(store.TargetAccount, strconv.FormatInt(p.AccountID, 10), p.Account)
		return e
	}
	done, err := ExecutePurge(ctx, r.Store, p.ID, PurgeOptions{Grace: r.Grace, Audit: audit, Logger: log})
	var cancelled *PurgeCancelledError
	switch {
	case errors.Is(err, ErrPurgeRunning):
		log.Debug("purge executed elsewhere", "purge", p.ID)
	case errors.Is(err, ErrSyncRunning):
		log.Info("purge postponed: the account is being synced, filled or imported into", "purge", p.ID, "account", p.Account)
	case errors.As(err, &cancelled):
		log.Warn("purge cancelled", "purge", p.ID, "account", p.Account, "reason", cancelled.Err.Error())
	case errors.Is(err, store.ErrStale):
		// It fails the same way at every check until an admin cancels it.
		log.Error("purge cannot go on; cancel it", "purge", p.ID, "account", p.Account, "err", err,
			"cancel_with", r.purgeCancelCommand(ctx, p))
	case err != nil && ctx.Err() == nil:
		log.Error("purge failed; it resumes at the next check", "purge", p.ID, "account", p.Account, "err", err)
	case err == nil:
		log.Info("account deleted completely", "purge", p.ID, "account", p.Account, "locations", done.Locations,
			"deleted", done.Deleted, "kept", done.Kept)
	}
}

// purgeCancelCommand is the command that cancels p, with the account's
// current owner.
func (r *Retention) purgeCancelCommand(ctx context.Context, p *store.AccountPurge) string {
	cmd := "./archivum account purge " + shellWord(p.Account)
	if a, err := r.Store.GetAccount(ctx, p.AccountID); err == nil && a.OwnerID != nil {
		if u, err := r.Store.GetUserByID(ctx, *a.OwnerID); err == nil {
			cmd += " --user " + shellWord(u.Name)
		}
	}
	return cmd + " --cancel"
}

// shellWord quotes s for a shell unless it is plain.
func shellWord(s string) string {
	for _, c := range s {
		if !isPlainShellChar(c) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// isPlainShellChar reports whether c needs no quoting in a shell word.
func isPlainShellChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._@+-", c)
}
