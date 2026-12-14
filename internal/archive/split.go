package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/jobs"
	"github.com/keepia/archive/internal/store"
)

// The jobs of the storage split and the separation (#35, part 3): the
// file work around store.SettleRow. Per row, the copies' files are
// written (blobstore.Put into each store that needs one, from the row's
// file) before the row's transaction, which checks that they are still
// there; a crash between the two leaves a file without a row, which the
// retry finds and uses. No job deletes a row; a moved row's old file is
// queued in blob_removals for the retention grace period.

// Retry delays of the split and separation jobs: a deferred row, a pause
// at the disk reserve and a store that still shares rows wait this long
// before the job looks again (doubled per attempt up to the cap).
const (
	storeJobRetryFirst = 5 * time.Minute
	storeJobRetryCap   = time.Hour
)

// maxWaitAttempts bounds the attempts one wait spends before the walk
// starts again. A walk's steps (jobs.Continue) reset the job's attempts,
// so the pause of a wait would never grow past storeJobRetryFirst: the
// n-th wait of a run instead takes min(n, maxWaitAttempts) failed
// attempts, whose backoff doubles (5, 10, 20, 40, 60, 60 minutes, with
// jitter), so a row that stays deferred (a proposed deletion run) is
// walked again ever less often, at most every few hours.
const maxWaitAttempts = 6

// waitOver reports whether the attempt of a waiting job ends its n-th
// wait (n from 1): the earlier attempts of the wait return an error.
func waitOver(attempt, n int) bool {
	return attempt > min(max(n, 1), maxWaitAttempts)
}

// Error codes of the split and separation jobs (jobs.last_error).
const (
	// CodeSplitDeferred: rows wait for an open deletion run or a message
	// job; the job takes them up after a pause.
	CodeSplitDeferred = "deferred"
	// CodeDiskLow: free disk space is below KEEPIA_ARCHIVE_MIN_FREE_DISK;
	// the job pauses.
	CodeDiskLow = "disk_low"
	// CodeStillShared: the separated store still shares rows (a row the
	// split or the separation skipped, or the split has not reached it).
	CodeStillShared = "still shared"
)

// storeJobBatch is the rows a split or separation step examines before it
// records its cursor.
const storeJobBatch = 200

// splitLogEvery is how often (in rows examined) the split logs progress.
const splitLogEvery = 10_000

// StoreSplitter runs the store_split and store_separate jobs.
type StoreSplitter struct {
	Store  *store.Store
	Blobs  *blobstore.Store
	Logger *slog.Logger
	// DataDir is the directory whose file system holds the message files;
	// MinFree the reserve below which the jobs pause (0: off).
	DataDir string
	MinFree int64
	// Grace is how long the old file of a moved row stays
	// (KEEPIA_ARCHIVE_RETENTION_FILE_GRACE).
	Grace time.Duration

	// Test seams.
	batch        int                                 // rows per step; storeJobBatch if 0
	freeDisk     func() (uint64, error)              // DiskUsage(DataDir) if nil
	beforeSettle func(k store.MessageKey)            // after the files of a row were written
	afterSettle  func(k store.MessageKey, err error) // after a row's transaction
	// beforeConvert runs before each batch of the job content_crypt; an
	// error ends the step with it (a crash between two batches).
	beforeConvert func(account int64, after string) error
}

// Kinds returns the job kinds to register in a pool.
func (x *StoreSplitter) Kinds() []jobs.Kind {
	return []jobs.Kind{
		{Name: store.JobStoreSplit, Handler: x.split, MaxAttempts: store.StoreJobMaxAttempts,
			RetryFirst: storeJobRetryFirst, RetryCap: storeJobRetryCap},
		{Name: store.JobStoreSeparate, Handler: x.separate, MaxAttempts: store.StoreJobMaxAttempts,
			RetryFirst: storeJobRetryFirst, RetryCap: storeJobRetryCap},
		{Name: store.JobContentCrypt, Handler: x.contentCrypt, MaxAttempts: store.StoreJobMaxAttempts,
			RetryFirst: storeJobRetryFirst, RetryCap: storeJobRetryCap},
	}
}

// Register adds the kinds to a registry.
func (x *StoreSplitter) Register(r *jobs.Registry) error {
	for _, k := range x.Kinds() {
		if err := r.Register(k); err != nil {
			return err
		}
	}
	return nil
}

func (x *StoreSplitter) log() *slog.Logger {
	if x.Logger == nil {
		return slog.Default()
	}
	return x.Logger
}

func (x *StoreSplitter) batchSize() int {
	if x.batch > 0 {
		return x.batch
	}
	return storeJobBatch
}

// diskLow returns a retryable error while free disk space is below the
// reserve.
func (x *StoreSplitter) diskLow() error {
	if x.MinFree <= 0 {
		return nil
	}
	free := x.freeDisk
	if free == nil {
		free = func() (uint64, error) {
			f, _, err := DiskUsage(x.DataDir)
			return f, err
		}
	}
	f, err := free()
	if err != nil {
		return fmt.Errorf("free disk space: %w", err)
	}
	if f < uint64(x.MinFree) { //nolint:gosec // MinFree is positive here
		return jobs.Code(CodeDiskLow, fmt.Errorf("free disk space %d bytes is below the reserve of %d bytes; paused", f, x.MinFree))
	}
	return nil
}

// splitCursor is the payload of the split job.
type splitCursor struct {
	// After is the seq the pass continues after.
	After int64 `json:"after,omitempty"`
	// From is the lowest seq deferred in this pass (0: none).
	From int64 `json:"from,omitempty"`
	// Wait: the pass ended with deferred rows; the next attempt starts
	// over from From after a pause. Waits counts the waits of the run.
	Wait  bool `json:"wait,omitempty"`
	Waits int  `json:"waits,omitempty"`
	// Again: this walk goes over rows an earlier walk of the run
	// examined (after a wait, or a further pass); it does not count them
	// again.
	Again bool `json:"again,omitempty"`
	// Started: the run reset the progress.
	Started bool `json:"started,omitempty"`
	// Copied and Skipped: this pass made a copy, skipped a row.
	Copied  bool `json:"copied,omitempty"`
	Skipped bool `json:"skipped,omitempty"`
	// Idle counts the passes in a row that made no copy, Passes the
	// passes of the run.
	Idle   int `json:"idle,omitempty"`
	Passes int `json:"passes,omitempty"`
}

// maxIdlePasses bounds the passes without a copy that the split makes
// while rows still have several holdings (a holding added behind the
// pass, by a store switch), maxPasses the passes of one run: a row that a
// pass cannot settle never keeps the job going. What is left shows in
// verify and is taken up by the next run (./ka storage split, a start).
const (
	maxIdlePasses = 2
	maxPasses     = 5
)

func parsePayload(p json.RawMessage, v any) error {
	if len(p) == 0 {
		return nil
	}
	if err := json.Unmarshal(p, v); err != nil {
		return jobs.Permanent(fmt.Errorf("payload: %w", err))
	}
	return nil
}

func continueWith(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return jobs.Continue(b)
}

// split is the handler of store.JobStoreSplit: it walks the rows of
// retired stores by seq and gives every further holder of a row a copy of
// its own (store.SettleRow). A pass that deferred rows waits and starts
// again from the first of them; a pass that skipped none ends the run
// once no row of a retired store has more than one holding.
func (x *StoreSplitter) split(ctx context.Context, j jobs.Job) error {
	var c splitCursor
	if err := parsePayload(j.Payload, &c); err != nil {
		return err
	}
	if c.Wait {
		if !waitOver(j.Attempt, c.Waits) {
			return jobs.Code(CodeSplitDeferred, errors.New("rows wait for a deletion run or a message job; looking again after a pause"))
		}
		c.Wait, c.After, c.From, c.Again = false, max(c.From-1, 0), 0, true
	}
	if err := x.diskLow(); err != nil {
		return err
	}
	if !c.Started {
		if err := x.Store.StartSplit(ctx); err != nil {
			return err
		}
		c.Started = true
		st, err := x.Store.SplitStatus(ctx)
		if err == nil {
			x.log().Info("storage split started", "messages", st.RowsTotal, "bytes", st.BytesTotal)
		}
	}
	rows, err := x.Store.SplitRows(ctx, c.After, x.batchSize())
	if err != nil {
		return err
	}
	var counts store.SplitCounts
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		counts.Examined++
		if r.Holders >= 2 {
			res, skipped, err := x.settle(ctx, r.Key, store.SettleMode{}, true)
			if err != nil {
				return err
			}
			switch {
			case skipped:
				counts.Skipped++
				c.Skipped = true
			case res.Deferred:
				counts.Deferred++
				if c.From == 0 {
					c.From = r.Seq
				}
			case len(res.Copies) > 0:
				c.Copied = true
			}
		}
		c.After = r.Seq
	}
	if c.Again {
		// Rows an earlier walk of this run counted: only the copies
		// count (in their transactions).
		counts = store.SplitCounts{}
	}
	if err := x.Store.AddSplitProgress(ctx, counts); err != nil {
		return err
	}
	if st, err := x.Store.SplitStatus(ctx); err == nil && st.RowsExamined/splitLogEvery != (st.RowsExamined-counts.Examined)/splitLogEvery {
		x.log().Info("storage split", "examined", st.RowsExamined, "of", st.RowsTotal, "copies", st.Copies,
			"bytes_written", st.BytesWritten, "skipped", st.Skipped, "deferred", st.Deferred)
	}
	if len(rows) == x.batchSize() {
		return continueWith(c)
	}
	// The pass is at its end.
	if c.From != 0 {
		c.Wait = true
		c.Waits++
		return continueWith(c)
	}
	if c.Copied {
		c.Idle = 0
	} else {
		c.Idle++
	}
	c.Passes++
	if !c.Skipped && c.Idle < maxIdlePasses && c.Passes < maxPasses {
		pending, err := x.Store.SplitPending(ctx)
		if err != nil {
			return err
		}
		if pending {
			c.After, c.Copied, c.Again = 0, false, true
			return continueWith(c)
		}
	}
	if err := x.Store.FinishSplit(ctx); err != nil {
		return err
	}
	st, err := x.Store.SplitStatus(ctx)
	if err == nil {
		lvl := slog.LevelInfo
		if st.Skipped > 0 {
			lvl = slog.LevelWarn
		}
		x.log().Log(ctx, lvl, "storage split finished", "examined", st.RowsExamined, "copies", st.Copies,
			"bytes_written", st.BytesWritten, "skipped", st.Skipped)
	}
	// The switches of a "not allowed" choice end with the split.
	seps, err := x.Store.OpenSeparations(ctx)
	if err != nil {
		return err
	}
	for _, s := range seps {
		if s.Reason != store.SwitchChoice {
			continue
		}
		if _, err := x.Store.FinishSeparation(ctx, s.To); err != nil {
			return err
		}
	}
	return nil
}

// separateCursor is the payload of an account's separation job.
type separateCursor struct {
	// To is the account's own store (set at the switch).
	To int64 `json:"to"`
	// After is the hash the walk continues after.
	After string `json:"after,omitempty"`
	// From is the lowest hash deferred in this walk.
	From string `json:"from,omitempty"`
	// Wait: the walk ended with deferred rows, or (Shared) with rows the
	// store still shares; the next attempt walks again from the first
	// holding after a pause. Waits counts the waits of the job.
	Wait   bool `json:"wait,omitempty"`
	Shared bool `json:"shared,omitempty"`
	Waits  int  `json:"waits,omitempty"`
	// Again: an earlier walk examined these holdings; they are not
	// counted again.
	Again bool `json:"again,omitempty"`
}

// separate is the handler of store.JobStoreSeparate: "a<id>" gives the
// account's store rows of its own, "g<id>" switches the accounts of a
// group that chose "not allowed".
func (x *StoreSplitter) separate(ctx context.Context, j jobs.Job) error {
	account, group, ok := store.ParseSeparateKey(j.Key)
	if !ok {
		return jobs.Permanent(fmt.Errorf("store_separate key %q", j.Key))
	}
	if group != 0 {
		return x.separateGroup(ctx, group)
	}
	var c separateCursor
	if err := parsePayload(j.Payload, &c); err != nil {
		return err
	}
	if c.To == 0 {
		return jobs.Permanent(fmt.Errorf("store_separate %s: no store in the payload", j.Key))
	}
	if c.Wait {
		if !waitOver(j.Attempt, c.Waits) {
			if c.Shared {
				return jobs.Code(CodeStillShared, fmt.Errorf("the message store %d of account %d still shares rows with other stores; looking again after a pause", c.To, account))
			}
			return jobs.Code(CodeSplitDeferred, errors.New("rows wait for a deletion run or a message job; looking again after a pause"))
		}
		c.Wait, c.Shared, c.From, c.After, c.Again = false, false, "", "", true
	}
	if err := x.diskLow(); err != nil {
		return err
	}
	sep, err := x.Store.SeparationOf(ctx, c.To)
	if err != nil {
		return err
	}
	if sep.FinishedAt != nil {
		return nil
	}
	holdings, err := x.Store.HoldingsOf(ctx, c.To, c.After, x.batchSize())
	if err != nil {
		return err
	}
	var counts store.SeparationCounts
	for _, h := range holdings {
		if err := ctx.Err(); err != nil {
			return err
		}
		counts.Examined++
		res, skipped, err := x.settle(ctx, h.Row, store.SettleMode{Separate: c.To, Separation: sep.ID}, h.Retired)
		if err != nil {
			return err
		}
		switch {
		case skipped:
			counts.Skipped++
		case res.Deferred && c.From == "":
			c.From = h.Row.SHA256
		}
		c.After = h.Row.SHA256
	}
	if c.Again {
		counts = store.SeparationCounts{} // moves and copies count in their transactions
	}
	if err := x.Store.AddSeparationProgress(ctx, sep.ID, counts); err != nil {
		return err
	}
	if len(holdings) == x.batchSize() {
		return continueWith(c)
	}
	if c.From != "" {
		c.Wait = true
		c.Waits++
		return continueWith(c)
	}
	done, err := x.Store.FinishSeparation(ctx, c.To)
	if err != nil {
		return err
	}
	if done {
		x.log().Info("storage separation finished", "account", account, "store", c.To)
		return nil
	}
	// Rows of retired stores that others hold too wait for the split, a
	// skipped row for a restore: walk again from the first holding after
	// a pause (a row the walk skipped lies anywhere before its end).
	// ./ka storage split starts the walk at once.
	c.Wait, c.Shared, c.From, c.After = true, true, "", ""
	c.Waits++
	return continueWith(c)
}

// separateGroup switches every account on a group's store to a store of
// its own, one transaction each, and then retires the group store, which
// queues the split.
func (x *StoreSplitter) separateGroup(ctx context.Context, group int64) error {
	storeID, retired, err := x.Store.GroupStore(ctx, group)
	if errors.Is(err, store.ErrNotFound) || retired {
		return nil
	}
	if err != nil {
		return err
	}
	accounts, err := x.Store.AccountsOnStore(ctx, storeID)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := store.TargetedEntry(store.ActorCLI, "account.storage_separate")
		e.Detail("by", store.JobStoreSeparate)
		sw, err := x.Store.SwitchStore(store.WithAudit(ctx, e), a, store.SwitchChoice)
		switch {
		case errors.Is(err, store.ErrOwnStore), errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return fmt.Errorf("switch account %d: %w", a, err)
		}
		x.log().Info("account switched to its own message store", "account", a, "from", sw.From, "to", sw.To)
	}
	ok, err := x.Store.RetireGroupStore(ctx, storeID)
	if err != nil {
		return err
	}
	if !ok {
		// An account entered meanwhile (account_store_for gave it the
		// group store before the choice was visible): switch it too.
		return continueWith(struct{}{})
	}
	x.log().Info("group message store retired; the storage split is queued", "group", group, "store", storeID)
	return nil
}

// settle writes the files a row needs and settles it (store.SettleRow);
// a row that is deferred gets no file.
// skipped is true when the row's file cannot be read (missing, damaged,
// or its content does not match its hash): verify reports it, and a later
// run takes it up after a restore.
func (x *StoreSplitter) settle(ctx context.Context, k store.MessageKey, mode store.SettleMode, retired bool) (res store.SettleResult, skipped bool, err error) {
	// A deferred row gets no file written (SettleRow checks again).
	if deferred, err := x.Store.RowDeferred(ctx, k); err != nil || deferred {
		return store.SettleResult{Deferred: deferred}, false, err
	}
	holders, err := x.Store.RowHolders(ctx, k)
	if err != nil {
		return res, false, err
	}
	need := neededStores(k, holders, mode, retired)
	paths := map[int64]string{}
	created := map[int64]bool{}
	defer func() {
		// A file this call created that the row does not use goes again.
		for t, c := range created {
			if !c || containsStore(res.Used, t) {
				continue
			}
			if rerr := x.Store.ScheduleBlobRemoval(context.WithoutCancel(ctx), store.MessageKey{Store: t, SHA256: k.SHA256}, time.Now()); rerr != nil {
				x.log().Warn("cannot schedule the removal of an unused copy", "store", t, "sha256", k.SHA256, "err", rerr)
			}
		}
	}()
	exists := func(t int64) bool {
		f, err := x.Blobs.Open(paths[t])
		if err != nil {
			return false
		}
		_ = f.Close()
		return true
	}
	for attempt := 0; ; attempt++ {
		for _, t := range need {
			if _, ok := paths[t]; ok && exists(t) {
				continue
			}
			b, c, unreadable, err := x.copyFile(k, t)
			if unreadable != nil {
				x.log().Warn("storage split: the message file cannot be copied; the row is skipped",
					"store", k.Store, "sha256", k.SHA256, "err", unreadable)
				return res, true, nil
			}
			if err != nil {
				return res, false, err
			}
			paths[t] = b.Path
			created[t] = created[t] || c
		}
		if x.beforeSettle != nil {
			x.beforeSettle(k)
		}
		res, err = x.Store.SettleRow(ctx, k, mode, paths, exists, x.Grace)
		if x.afterSettle != nil {
			x.afterSettle(k, err)
		}
		if err != nil || len(res.Missing) == 0 {
			return res, false, err
		}
		if attempt == 2 {
			return res, false, fmt.Errorf("row (%d, %s): the files of stores %v vanished before the commit", k.Store, k.SHA256, res.Missing)
		}
		need = res.Missing
		for _, t := range need {
			delete(paths, t)
		}
	}
}

// neededStores are the stores SettleRow will want a file for, as far as
// the unlocked holders tell: for a row of a retired store every holder
// after the keeper (the split's rule), for a separation's row of an
// active store the separation's own store (a move or a copy). SettleRow
// reports any other it needs as missing.
func neededStores(k store.MessageKey, holders []int64, mode store.SettleMode, retired bool) []int64 {
	if mode.Encrypt != 0 {
		if retired && len(holders) == 1 && holders[0] == mode.Encrypt {
			return []int64{mode.Encrypt}
		}
		return nil
	}
	if mode.Separate != 0 && !retired {
		return []int64{mode.Separate}
	}
	var out []int64
	for _, h := range holders[min(1, len(holders)):] {
		if h != k.Store {
			out = append(out, h)
		}
	}
	return out
}

func containsStore(s []int64, v int64) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// readTracker records an error of the reader Put copies from: an error
// there is the source file's (unreadable or damaged), not the target's.
type readTracker struct {
	r   io.Reader
	err error
}

func (t *readTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		t.err = err
	}
	return n, err
}

// copyFile writes row k's file into store t. unreadable is set when the
// source cannot be read or its content does not hash to k: the row is
// skipped then. err is any other failure (the target's disk).
func (x *StoreSplitter) copyFile(k store.MessageKey, t int64) (b blobstore.Blob, created bool, unreadable, err error) {
	f, err := x.Blobs.OpenMessageIn(k.Store, k.SHA256)
	if err != nil {
		return b, false, err, nil
	}
	defer func() { _ = f.Close() }()
	src := &readTracker{r: f}
	errMismatch := errors.New("content does not match its hash")
	b, created, err = x.Blobs.Put(src, blobstore.StoreFor(func(h string) (int64, bool, error) {
		if h != k.SHA256 {
			return 0, false, fmt.Errorf("%w: reads as %s", errMismatch, h)
		}
		return t, false, nil
	}))
	switch {
	case src.err != nil:
		return b, false, src.err, nil
	case errors.Is(err, errMismatch):
		return b, false, err, nil
	case err != nil:
		return b, false, nil, fmt.Errorf("copy (%d, %s) into store %d: %w", k.Store, k.SHA256, t, err)
	}
	return b, created, nil, nil
}
