package archive_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// blockedLoopback is the stored error of a run against a test server that
// is not allowed.
const blockedLoopback = "the IMAP server has an internal address (127.0.0.1); to allow it, add it to ARCHIVUM_IMAP_ALLOWED_NETWORKS"

// int64Row returns the one number a query answers.
func (f *fixture) int64Row(sql string, args ...any) (n int64) {
	f.t.Helper()
	if err := pgxRow(f, sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// An account whose server is blocked fails visibly and loses nothing: the
// run is failed, its error names address and setting, the log names the
// account, and once the address is allowed the next sync fetches exactly
// what waited.
// Counter-proof: without the check in imapsync.Dial the blocked sync
// succeeds.
func TestBlockedSyncCatchesUp(t *testing.T) {
	u := imapmemserver.NewUser("alice", "pw")
	createMailboxes(t, u, "INBOX")
	appendMsg(t, u, "INBOX", rawMessage("m1", "one"))
	appendMsg(t, u, "INBOX", rawMessage("m2", "two"))
	f := newFixture(t, u)
	f.addAccount("work", "alice", "pw")
	f.addAccount("never", "alice", "pw") // its first sync is a blocked one
	work, _ := f.account("work")
	never, _ := f.account("never")
	r := f.syncer.SyncAccount(f.ctx, work)
	expectResult(t, r, 2, 2)
	uid := f.lastUID(work, "INBOX")

	f.syncer.IMAP.AllowedNetworks = nil
	appendMsg(t, u, "INBOX", rawMessage("m3", "three"))
	appendMsg(t, u, "INBOX", rawMessage("m4", "four"))

	var synced testwait.Signal
	runner := &archive.Runner{Syncer: f.syncer, CheckEvery: 10 * time.Millisecond, AfterSync: synced.Notify}
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()
	runner.EnqueueWith(archive.SyncOptions{Reconcile: true}, work.ID, never.ID)
	for _, acc := range []*store.Account{work, never} {
		testwait.Until(t, &synced, "a failed run of "+acc.Name, func() bool { return f.health(acc.ID).FailureStreak > 0 })
	}
	cancel()
	<-done
	for _, acc := range []*store.Account{work, never} {
		if got := f.lastRunError(acc.Name); got != blockedLoopback {
			t.Errorf("%s: run error %q, want %q", acc.Name, got, blockedLoopback)
		}
		if runs, err := f.store.LastRuns(f.ctx); err != nil || runs[acc.ID].Status != "failed" {
			t.Errorf("%s: run %+v, %v", acc.Name, runs[acc.ID], err)
		}
		if n := f.health(acc.ID).FailureStreak; n != 1 {
			t.Errorf("%s: %d failures in a row, want 1", acc.Name, n)
		}
		found := false
		for line := range strings.Lines(f.logs.String()) {
			found = found || strings.Contains(line, "level=ERROR") && strings.Contains(line, `msg="sync failed" account=`+acc.Name+" ") &&
				strings.Contains(line, blockedLoopback)
		}
		if !found {
			t.Errorf("no error line names %s:\n%s", acc.Name, f.logs)
		}
	}
	if n := f.lastUID(work, "INBOX"); n != uid {
		t.Errorf("last UID %d, was %d", n, uid)
	}
	if n := f.int64Row(`SELECT count(*) FROM message_locations WHERE gone_at IS NOT NULL`); n != 0 {
		t.Errorf("%d messages marked as gone", n)
	}

	f.syncer.IMAP.AllowedNetworks = imaptest.Loopback
	expectResult(t, f.syncer.SyncAccount(f.ctx, work), 2, 2)
	expectResult(t, f.syncer.SyncAccount(f.ctx, never), 4, 4)
	locations, _ := f.stats()
	if locations["work"] != 4 || locations["never"] != 4 || f.health(work.ID).FailureStreak != 0 || f.health(never.ID).FailureStreak != 0 {
		t.Errorf("messages %v, failures %d and %d", locations, f.health(work.ID).FailureStreak, f.health(never.ID).FailureStreak)
	}
}

// A blocked recurring fill fails, counts in its health and stays active;
// once allowed, the next run imports what arrived meanwhile. The log names
// the account at the warning level.
func TestBlockedFill(t *testing.T) {
	c := &clock{now: time.Now()}
	u := recurringUser(t, c.Now())
	f := newFixture(t, u)
	acc := f.smtpAccount()
	fill := f.createRecurringFill(acc, "secret")
	filler := f.recurringFiller(c)
	if got := runFill(t, filler, fill.ID); got.Status != store.FillOK {
		t.Fatalf("first run %+v", got)
	}
	before := f.int64Row(`SELECT count(*) FROM message_locations`)

	imaptest.AppendAt(t, u, "INBOX", fillMessage("waiting"), c.Now().Add(-12*time.Hour))
	filler.IMAP.AllowedNetworks = nil
	got := runFill(t, filler, fill.ID)
	if got.Status != store.FillFailed || got.Error != blockedLoopback || !got.KeepRunning || got.PasswordEnc == nil {
		t.Fatalf("blocked run %+v", got)
	}
	h, err := f.store.FillHealth(f.ctx, nil)
	if err != nil || h[fill.ID].FailureStreak != 1 {
		t.Errorf("health %+v, %v", h[fill.ID], err)
	}
	if l := f.logs.String(); !strings.Contains(l, `level=WARN msg="fill cannot connect"`) || !strings.Contains(l, "account=journal err=") {
		t.Errorf("no warning names the account:\n%s", l)
	}

	filler.IMAP.AllowedNetworks = imaptest.Loopback
	if got := runFill(t, filler, fill.ID); got.Status != store.FillOK {
		t.Fatalf("after allowing %+v", got)
	}
	if n := f.int64Row(`SELECT count(*) FROM message_locations`); n != before+1 {
		t.Errorf("%d messages, want %d", n, before+1)
	}
	if h, err := f.store.FillHealth(f.ctx, nil); err != nil || h[fill.ID].FailureStreak != 0 {
		t.Errorf("health after allowing %+v, %v", h[fill.ID], err)
	}
}
