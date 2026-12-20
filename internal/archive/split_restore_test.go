package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/pklnx/archivum/internal/store"
)

// TestSettleFileVanishes (finding 2 of the review of pklnx/archivum#46): a
// file a split copy needs is removed between its write and the row's
// transaction (as a sweep of a due removal of an unused copy, or verify
// --fix-orphans, can). SettleRow checks under the shared blob lock that
// each copy's file is still there, so the copy is not committed without
// its file: settle writes it again and the split ends as an uninterrupted
// one, with every copy's file readable. Counter-proof: drop "|| !exists(t)"
// in SettleRow, and verify reports bob's copy missing ("verify").
func TestSettleFileVanishes(t *testing.T) {
	e := legacyThree(t)
	before := e.view()
	removed := false
	e.sp.beforeSettle = func(k store.MessageKey) {
		if removed || k.SHA256 != e.shas["m1"] {
			return
		}
		removed = true
		if err := e.blobs.RemoveIn(e.storeOf("bob"), k.SHA256); err != nil {
			t.Error(err)
		}
	}
	e.runJobs()
	if !removed {
		t.Fatal("the hook did not run for m1")
	}
	e.finalSplit(before)
	for _, s := range []int64{e.storeOf("bob"), e.storeOf("carol")} {
		if err := e.fileOK(s, e.shas["m1"]); err != nil {
			t.Fatalf("copy of m1 in store %d: %v", s, err)
		}
	}
}

// damage overwrites the file of (store, sha) and returns a function that
// restores it.
func (e *splitEnv) damage(storeID int64, sha string) (restore func()) {
	e.t.Helper()
	f, err := e.blobs.OpenMessageIn(storeID, sha)
	if err != nil {
		e.t.Fatal(err)
	}
	path := filepath.Join(e.blobs.Root(), f.Path())
	_ = f.Close()
	orig, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	return func() {
		e.t.Helper()
		if err := os.WriteFile(path, orig, 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
}

// separationSkipsFirst is the start of TestSeparationAfterRestore: alice
// and ben on the waiting group's store G share m1; alice alone has m2 and
// m3. Alice is separated, one holding per step; the file of the first of
// her holdings by hash is damaged, so the walk skips that row, settles the
// others, and ends with her store still sharing a row of G. It returns
// the job's key and the function that restores the file.
func separationSkipsFirst(t *testing.T) (e *splitEnv, key string, restore func()) {
	t.Helper()
	e, _ = waitingTwo(t)
	e.save("alice", "m3")
	g := e.storeOf("alice")
	shas := []string{e.shas["m1"], e.shas["m2"], e.shas["m3"]}
	slices.Sort(shas)
	restore = e.damage(g, shas[0])
	e.sp.batch = 1
	sw, err := e.st.SwitchStore(store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.storage_separate")),
		e.acc["alice"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	key = fmt.Sprintf("a%d", e.acc["alice"].ID)
	e.runJobs()
	if s := e.jobState(store.JobStoreSeparate, key); s != "queued "+CodeStillShared {
		t.Fatalf("separation with a damaged file: %s\n%s", s, e.logs.String())
	}
	if got := e.sharing(); len(got) == 0 {
		t.Fatal("nothing shared after the skipped row")
	}
	sep, err := e.st.SeparationOf(e.ctx, sw.To)
	if err != nil || sep.FinishedAt != nil || sep.Skipped != 1 || sep.Examined != 3 {
		t.Fatalf("separation after the first walk: %+v %v", sep, err)
	}
	return e, key, restore
}

// TestSeparationAfterRestore (finding 2 of the second review of
// pklnx/archivum#46): a separation that skipped a damaged file finishes
// once the file is restored, whether the job looks again after its pause
// or ./archivum storage split starts it at once: the walk that ended still
// sharing starts again from the first holding, so the skipped row (before
// the last step's cursor) is taken up. A walk again after a pause does
// not count the holdings again; a restart is a new walk and does.
// Counter-proofs: end such a walk with the CodeStillShared error and the
// last step's cursor (as before the fix), and the pause case stays
// "queued still shared"; let RestartStoreJobs only enqueue (EnqueueJobs
// keeps a waiting job's payload and its time), and the restart case stays
// "queued still shared"; count the holdings of every walk (no Again), and
// the pause case's counters say 4 examined ("counters").
func TestSeparationAfterRestore(t *testing.T) {
	for _, how := range []string{"after its pause", "storage split"} {
		t.Run(how, func(t *testing.T) {
			e, key, restore := separationSkipsFirst(t)
			restore()
			if how == "after its pause" {
				e.due()
			} else {
				sw, err := e.st.SeparationOf(e.ctx, e.storeOf("alice"))
				if err != nil {
					t.Fatal(err)
				}
				// As ./archivum storage split builds them.
				split := store.SplitJob()
				split.RequeueIfRunning = true
				j := store.SeparateAccountJob(sw.Account, sw.To)
				j.RequeueIfRunning = true
				if _, err := e.st.RestartStoreJobs(e.ctx, []store.NewJob{split, j}); err != nil {
					t.Fatal(err)
				}
			}
			e.runJobs()
			if s := e.jobState(store.JobStoreSeparate, key); s != "done" {
				t.Fatalf("after the restore: separation %s\n%s", s, e.logs.String())
			}
			if got := e.sharing(); len(got) != 0 {
				t.Fatalf("still shared: %v", got)
			}
			if m := e.holdingsMismatch(); len(m) != 0 {
				t.Fatalf("holdings: %v", m)
			}
			sep, err := e.st.SeparationOf(e.ctx, e.storeOf("alice"))
			// A restart is a new walk: it counts the holding it examines.
			examined := int64(3)
			if how == "storage split" {
				examined = 4
			}
			if err != nil || sep.FinishedAt == nil || sep.Examined != examined || sep.Skipped != 1 || sep.Moves+sep.Copies != 3 {
				t.Fatalf("counters: %+v %v", sep, err)
			}
		})
	}
}

// TestSplitRestartKeepsFigures: ./archivum storage split restarts a split that
// has not finished (here: it copied m2 and waits for m1's message job)
// as a new walk; the run keeps the copies it made before, their bytes and
// the figures per group, so status and the storage.split audit entries
// count every copy of the run. A run started after a finished one counts
// from 0. Counter-proof: let StartSplitState set copies and bytes_written
// to 0 and ResetSplitGroups empty store_split_groups unconditionally (as
// before), and the restarted run reports 2 copies ("progress"); empty
// only store_split_groups unconditionally, and the audit entries add up to
// 2 copies ("audit"); let it set started_at to now() always, and the
// run's start moves ("progress").
func TestSplitRestartKeepsFigures(t *testing.T) {
	e := legacyThree(t)
	before := e.view()
	m1 := store.MessageKey{Store: 0, SHA256: e.shas["m1"]}
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: store.MessageJobKey(m1),
		MessageSHA256: m1.SHA256, StoreID: 0, Priority: 1, MaxAttempts: 5}}, true); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued deferred" {
		t.Fatalf("with m1's job queued: %s", s)
	}
	st, err := e.st.SplitStatus(e.ctx)
	if err != nil || st.Copies != 1 || st.FinishedAt != nil {
		t.Fatalf("before the restart: %+v %v", st, err)
	}
	started := st.StartedAt
	e.exec(`UPDATE jobs SET state = 'done', finished_at = now() WHERE kind = $1`, store.JobAttachmentText)
	// As ./archivum storage split restarts it.
	split := store.SplitJob()
	split.RequeueIfRunning = true
	if _, err := e.st.RestartStoreJobs(e.ctx, []store.NewJob{split}); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	e.finalSplit(before)
	st, err = e.st.SplitStatus(e.ctx)
	want := int64(len(splitRaw("m1"))*2 + len(splitRaw("m2")))
	if err != nil || st.Copies != 3 || st.BytesWritten != want || st.RowsExamined != st.RowsTotal || st.Deferred != 0 ||
		st.StartedAt == nil || started == nil || !st.StartedAt.Equal(*started) {
		t.Fatalf("progress: %+v %v", st, err)
	}
	if n := e.int(`SELECT coalesce(sum((details->>'copies')::bigint), 0) FROM audit_log WHERE action = 'storage.split'`); n != 3 {
		t.Fatalf("audit: copies %d, want 3", n)
	}
	if n := e.int(`SELECT coalesce(sum((details->>'bytes')::bigint), 0) FROM audit_log WHERE action = 'storage.split'`); n != want {
		t.Fatalf("audit: bytes %d, want %d", n, want)
	}
	// A new run after the finished one starts from 0.
	if err := e.st.StartSplit(e.ctx); err != nil {
		t.Fatal(err)
	}
	st, err = e.st.SplitStatus(e.ctx)
	if err != nil || st.Copies != 0 || st.BytesWritten != 0 || st.FinishedAt != nil || !st.StartedAt.After(*started) {
		t.Fatalf("new run: %+v %v", st, err)
	}
	if n := e.int(`SELECT count(*) FROM store_split_groups`); n != 0 {
		t.Fatalf("new run: %d groups", n)
	}
}
