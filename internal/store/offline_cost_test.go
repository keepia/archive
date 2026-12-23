package store_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestOfflineChangesCost measures the triggers of 00060_offline_changes
// (pklnx/archivum#245, part 1): MAIL_ARCHIVE_BENCH_ROUNDS (default 3)
// times, in turn without and with them and each time in a new database, it
// imports MAIL_ARCHIVE_BENCH_MESSAGES messages (default 100,000) of 2 KB
// text in batches of 100 as a sync does, reconciles the folder without a
// change, then with other flags on every message, and extracts the index
// data of all again as reindex does. With the triggers it logs the size of
// the log, then the time of a feed check of ten devices without a message
// in that reindex, in the same store and in another one, and that of the
// migration. It measures the database only, without the parsing and the
// files, so the share of the triggers is an upper bound. It asserts
// nothing about time and runs only with MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestOfflineChangesCost -v -timeout 2h ./internal/store/
func TestOfflineChangesCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 100000)
	for round := range benchSize(t, "MAIL_ARCHIVE_BENCH_ROUNDS", 3) {
		// Each order as often as the other, to even out a drift.
		for _, on := range []bool{round%2 == 1, round%2 == 0} {
			t.Run(fmt.Sprintf("round %d, triggers %v", round+1, on), func(t *testing.T) { offlineCost(t, n, on) })
		}
	}
}

func offlineCost(t *testing.T, n int, on bool) {
	w := newOfflineWorld(t)
	benchTablespace(t, w.c)
	storetest.Deduplicate(t, w.st)
	if !on {
		for _, trg := range strings.Fields(w.str(`SELECT string_agg(tgrelid::regclass || '.' || tgname, ' ') FROM pg_trigger WHERE tgname LIKE '%offline%'`)) {
			table, name, _ := strings.Cut(trg, ".")
			w.exec(`ALTER TABLE ` + table + ` DISABLE TRIGGER ` + name)
		}
	}
	alice := w.user("alice")
	acc, fo := w.imap(alice, "mail")
	other, err := w.st.CreateGroupWith(w.ctx, "other", false)
	w.must(err)
	near, far := w.user("bob"), w.userIn("carol", other.ID)
	w.imap(near, "near")
	w.imap(far, "far")

	timed := func(what string, fn func()) {
		w.exec(`CHECKPOINT`)
		wal, start := walLSN(t, w.c), time.Now()
		fn()
		took := time.Since(start)
		t.Logf("%s: %v, WAL %s MB", what, took.Round(time.Millisecond),
			w.str(`SELECT round(pg_wal_lsn_diff(pg_current_wal_lsn(), $1::text::pg_lsn) / 1048576, 1)`, wal))
	}
	index := func(i int) store.IndexData {
		return store.IndexData{BodyText: strings.Repeat(fmt.Sprintf("word%d mail%d text%d ", i%5000, i%977, i%89), 80),
			To: "anna@example.com", ThreadID: fmt.Sprintf("t%d@example.com", i/3)}
	}
	batches := func(fn func(from, to int)) {
		for i := 0; i < n; i += 100 {
			fn(i, min(i+100, n))
		}
	}
	hash := func(i int) string { return fmt.Sprintf("0f%062x", i) }
	timed("import", func() {
		lookup := w.st.NewLookup(acc.ID)
		batches(func(from, to int) {
			var metas []store.MessageMeta
			var locs []store.Location
			for i := from; i < to; i++ {
				lk, _, err := lookup.Find(w.ctx, hash(i))
				w.must(err)
				metas = append(metas, store.MessageMeta{SHA256: hash(i), Size: 20000, StoredPath: fmt.Sprintf("p%d", i), MessageID: fmt.Sprintf("m%d@example.com", i),
					Subject: fmt.Sprintf("subject %d", i), From: "sender@example.com", SentAt: old, Lookup: &lk, IndexData: index(i)})
				locs = append(locs, store.Location{FolderID: fo.ID, UIDValidity: 1, UID: uint32(i + 1), Flags: []string{`\Seen`}, InternalDate: *old}) //nolint:gosec // small
			}
			_, err := w.st.SaveBatch(w.ctx, fo.ID, uint32(to), metas, locs) //nolint:gosec // small
			w.must(err)
		})
	})
	w.exec(`VACUUM ANALYZE`)
	uids, same, flagged := make([]int64, n), make([]string, n), make([]string, n)
	for i := range n {
		uids[i], same[i], flagged[i] = int64(i+1), `\Seen`, `\Seen \Flagged`
	}
	reconcile := func(flags []string) func() {
		return func() {
			_, err := w.st.ReconcileFolder(w.ctx, fo.ID, 1, uids, flags)
			w.must(err)
		}
	}
	timed("reconcile without a change", reconcile(same))
	timed("reconcile without a change, again", reconcile(same))
	timed("reconcile with other flags", reconcile(flagged))
	w.exec(`ALTER TABLE messages DISABLE TRIGGER USER`)
	w.exec(`UPDATE messages SET index_version = 1`)
	w.exec(`ALTER TABLE messages ENABLE TRIGGER USER`)
	if !on {
		w.exec(`ALTER TABLE messages DISABLE TRIGGER messages_offline_update`)
	}
	w.exec(`VACUUM ANALYZE`)

	type device struct {
		user, id int64
		cursor   string
	}
	devices := map[string][]device{}
	if on {
		w.settled()
		for where, u := range map[string]int64{"the same store": near.ID, "another store": far.ID} {
			for range 10 {
				d := device{user: u, id: w.device(u)}
				p, err := w.feed.Changes(w.ctx, d.user, d.id, "")
				w.must(err)
				d.cursor = p.Cursor
				devices[where] = append(devices[where], d)
			}
		}
	}
	size := relationMB(t, w.c, "offline_changes")
	sid := w.copyOf(1).Store
	timed("reindex", func() {
		batches(func(from, to int) {
			batch := make([]store.Indexed, 0, 100)
			for i := from; i < to; i++ {
				batch = append(batch, store.Indexed{SHA256: hash(i), Store: sid, IndexData: index(i)})
			}
			done, err := w.st.SetIndexData(w.ctx, batch)
			w.must(err)
			if done != len(batch) {
				t.Fatalf("extracted %d of %d", done, len(batch))
			}
		})
	})
	if !on {
		return
	}
	t.Logf("log: %.1f MB before the reindex (%d messages imported and flagged), %.1f MB for the reindex", size, n, relationMB(t, w.c, "offline_changes")-size)
	w.settled()
	for where, list := range devices {
		for _, pass := range []string{"first check", "next check"} {
			var each []string
			for i := range list {
				start := time.Now()
				for more := true; more; {
					p, err := w.feed.Changes(w.ctx, list[i].user, list[i].id, list[i].cursor)
					w.must(err)
					if len(p.Locations)+len(p.Removed) > 0 {
						t.Fatal("an entry about another user's mail")
					}
					list[i].cursor, more = p.Cursor, p.More
				}
				each = append(each, time.Since(start).Round(100*time.Microsecond).String())
			}
			t.Logf("%s after the reindex, a device with nothing in it, %s: %s", pass, where, strings.Join(each, " "))
		}
	}
	storetest.DownAbove(t, w.st, 59)
	w.exec(`CHECKPOINT`)
	start := time.Now()
	_, err = w.st.Migrate(w.ctx)
	w.must(err)
	t.Logf("migration 00060 and later: %v", time.Since(start).Round(time.Millisecond))
}
