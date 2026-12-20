package archive

import (
	"context"
	"errors"
	"fmt"

	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
)

// The job content_crypt (#22, part 3a): it carries out an account's
// switch of content encryption. Switched on, it first moves the legacy
// rows that only the account holds (rows of store 0, or of a group store
// retired by a "not allowed" choice) into the account's store, with their
// files (store.SettleRow, SettleMode.Encrypt); then it converts the rows
// of the account's store with their attachment texts and envelopes in
// batches (store.ConvertContent), sealing rows that are plaintext or
// sealed under another key; switched off, it decrypts them. It ends the
// run (store.FinishContentCrypt) only when nothing is held from another
// store and nothing is in the wrong form; until then it waits, records why
// (content_crypt_runs.waiting, shown by ./archivum status) and walks again.
// Every step reads the state again, so a crash, a rerun or a switch in
// the other direction only repeats work that is idempotent.

// Error codes of content_crypt while it waits.
const (
	// CodeContentWaiting: rows wait for the separation, the split, a
	// restored file, a deletion run or a message job.
	CodeContentWaiting = "waiting"
)

// contentLogEvery: the job logs its progress every this many rows.
const contentLogEvery = 10_000

// contentCursor is the payload of content_crypt.
type contentCursor struct {
	// Run is the open run the cursor belongs to; a cursor of another run
	// (a switch meanwhile) starts afresh, without its wait.
	Run int64 `json:"run,omitempty"`
	// Convert: the moves of this walk are done; After is then the hash the
	// conversion continues after, else the holding the moves continue
	// after.
	Convert bool   `json:"convert,omitempty"`
	After   string `json:"after,omitempty"`
	// Counted: the run's total was set for this walk.
	Counted bool `json:"counted,omitempty"`
	// What the moves of this walk left, by reason.
	Separation int64 `json:"separation,omitempty"`
	Split      int64 `json:"split,omitempty"`
	File       int64 `json:"file,omitempty"`
	Deferred   int64 `json:"deferred,omitempty"`
	// Wait: the walk ended with rows left; the next attempts wait (Waits
	// counts the waits of the job) and then walk again.
	Wait  bool `json:"wait,omitempty"`
	Waits int  `json:"waits,omitempty"`
	// Again counts the walks started again at once since the last wait.
	Again int `json:"again,omitempty"`
}

// maxContentAgain is how many walks start again at once before the job
// waits anyway.
const maxContentAgain = 3

func (c *contentCursor) restart() {
	run, waits, again := c.Run, c.Waits, c.Again
	*c = contentCursor{Run: run, Waits: waits, Again: again}
}

// contentCrypt is the handler of store.JobContentCrypt, key "a<account>".
func (x *StoreSplitter) contentCrypt(ctx context.Context, j jobs.Job) error {
	account, ok := store.ParseContentCryptKey(j.Key)
	if !ok {
		return jobs.Permanent(fmt.Errorf("%s key %q", store.JobContentCrypt, j.Key))
	}
	var c contentCursor
	if err := parsePayload(j.Payload, &c); err != nil {
		return err
	}
	// A key created by the switch in another process (the first one).
	if err := x.Store.ReloadContentKeys(ctx); err != nil {
		return fmt.Errorf("content keys: %w", err)
	}
	st, err := x.Store.AccountContentState(ctx, account)
	if errors.Is(err, store.ErrNotFound) {
		return x.Store.AbandonContentCrypt(ctx, account)
	}
	if err != nil {
		return err
	}
	// A switch since the cursor was saved started a new run: its walk
	// starts from the beginning, with its own total, and does not wait.
	run, dir, err := x.Store.OpenContentCryptRunOf(ctx, account)
	if err != nil {
		return err
	}
	// An account that is on converts only in a reseal run after
	// `encryption rekey` (#22, part 3b): its rows are sealed again under
	// the current content key, without moves.
	reseal := st.State == store.ContentOn && dir == store.ContentRunReseal
	if (st.State == store.ContentOn && !reseal) || st.State == store.ContentOff {
		_, done, err := x.Store.FinishContentCrypt(ctx, account)
		if err == nil && done {
			err = x.retireOldKeys(ctx)
		}
		return err
	}
	if run != c.Run {
		c = contentCursor{Run: run}
	}
	if c.Wait {
		if !waitOver(j.Attempt, c.Waits) {
			return jobs.Code(CodeContentWaiting, fmt.Errorf("the content encryption of account %d waits; looking again after a pause (./archivum status says why)", account))
		}
		c.restart()
	}
	if err := x.diskLow(); err != nil {
		return err
	}
	seal := st.State == store.ContentEnabling || reseal
	if st.State == store.ContentEnabling && !c.Convert {
		return x.contentMoves(ctx, account, st, c)
	}
	if !c.Counted {
		n, err := x.Store.ContentWrongCount(ctx, st.Store, seal)
		if err != nil {
			return err
		}
		if err := x.Store.SetContentCryptTotal(ctx, account, n); err != nil {
			return err
		}
		if err := x.Store.SetContentCryptWaiting(ctx, account, "", 0); err != nil {
			return err
		}
		c.Counted, c.Convert = true, true
		x.log().Info("content encryption: converting", "account", account, "to", st.State, "rows", n)
	}
	if x.beforeConvert != nil {
		if err := x.beforeConvert(account, c.After); err != nil {
			return err
		}
	}
	b, err := x.Store.ConvertContent(ctx, account, st.Store, st.State, c.After, x.batchSize(), 0)
	if err != nil {
		return err
	}
	if b.Changed {
		// A switch meanwhile: the next step reads the new state.
		c.restart()
		return continueWith(c)
	}
	if b.Converted > 0 {
		if err := x.Store.AddContentCryptDone(ctx, account, int64(b.Converted)); err != nil {
			return err
		}
		if runs, err := x.Store.ContentCryptRuns(ctx); err == nil {
			for _, r := range runs {
				if r.Account == account && r.Done/contentLogEvery != (r.Done-int64(b.Converted))/contentLogEvery {
					x.log().Info("content encryption", "account", account, "converted", r.Done, "of", r.Total)
				}
			}
		}
	}
	if !b.End {
		c.After = b.Next
		return continueWith(c)
	}
	return x.contentEnd(ctx, account, st, c)
}

// contentMoves walks the account store's holdings and moves the legacy
// rows only it holds; then the conversion starts.
func (x *StoreSplitter) contentMoves(ctx context.Context, account int64, st store.ContentState, c contentCursor) error {
	if !c.Counted && c.After == "" {
		if err := x.Store.SetContentCryptWaiting(ctx, account, "", 0); err != nil {
			return err
		}
	}
	holdings, err := x.Store.HoldingsOf(ctx, st.Store, c.After, x.batchSize())
	if err != nil {
		return err
	}
	for _, h := range holdings {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.After = h.Row.SHA256
		if !h.Retired {
			c.Separation++
			continue
		}
		res, skipped, err := x.settle(ctx, h.Row, store.SettleMode{Encrypt: st.Store}, true)
		if err != nil {
			return err
		}
		switch {
		case skipped:
			c.File++
		case res.Deferred:
			c.Deferred++
		case res.Gone, res.Moved != 0:
		default:
			c.Split++
		}
	}
	if len(holdings) < x.batchSize() {
		c.Convert, c.After = true, ""
	}
	return continueWith(c)
}

// contentEnd ends the run when nothing is left, or records why it waits.
func (x *StoreSplitter) contentEnd(ctx context.Context, account int64, st store.ContentState, c contentCursor) error {
	state, done, err := x.Store.FinishContentCrypt(ctx, account)
	if err != nil {
		return err
	}
	if done {
		x.log().Info("content encryption switched", "account", account, "state", state)
		return x.retireOldKeys(ctx)
	}
	why, rows := "", int64(0)
	if st.State == store.ContentEnabling {
		h, err := x.Store.ContentHoldingsOf(ctx, st.Store)
		if err != nil {
			return err
		}
		switch {
		case c.File > 0:
			why, rows = store.ContentWaitFile, c.File
		case h.Active > 0:
			why, rows = store.ContentWaitSeparation, h.Active
		case h.Shared > 0:
			why, rows = store.ContentWaitSplit, h.Shared
			// The split takes them (it may have ended before they were
			// shared, or skipped them): queue it, a run going on runs
			// once more.
			j := store.SplitJob()
			j.RequeueIfRunning = true
			if _, err := x.Store.EnqueueJobs(ctx, []store.NewJob{j}, true); err != nil {
				return err
			}
		case c.Deferred > 0:
			why, rows = store.ContentWaitDeferred, c.Deferred
		}
	}
	if why == "" && c.Again < maxContentAgain {
		// Rows came in the wrong form meanwhile (moved in by the
		// separation, or a switch): walk again at once.
		c.restart()
		c.Again++
		return continueWith(c)
	}
	if why == "" {
		why = store.ContentWaitDeferred
	}
	if err := x.Store.SetContentCryptWaiting(ctx, account, why, rows); err != nil {
		return err
	}
	x.log().Warn("content encryption waits", "account", account, "reason", why, "rows", rows)
	c.Wait, c.Again = true, 0
	c.Waits++
	return continueWith(c)
}

// retireOldKeys retires the content keys no row names any more, after a
// run ended (a reseal or a switch off can leave an old key unused).
func (x *StoreSplitter) retireOldKeys(ctx context.Context) error {
	n, err := x.Store.RetireOldContentKeys(ctx)
	if err != nil {
		return fmt.Errorf("retire unused content keys: %w", err)
	}
	if n > 0 {
		x.log().Info("content keys retired", "keys", n)
	}
	return nil
}
