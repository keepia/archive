package store_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The cursor of the offline feed (#245, part 1): late commits, pages, the
// answers that ask for a new sync, new epochs, pruning and the migration.

// resync expects that a cursor is refused.
func (c *offlineClient) resync(what, cursor string) {
	c.w.t.Helper()
	if p, err := c.w.feed.Changes(c.w.ctx, c.user, c.device, cursor); !errors.Is(err, store.ErrResyncRequired) {
		c.w.t.Fatalf("%s: %+v %v, want ErrResyncRequired", what, p, err)
	}
}

// begin opens a transaction beside the world's connection.
func (w *offlineWorld) begin() pgx.Tx {
	w.t.Helper()
	tx, err := connect(w.t, w.url).Begin(w.ctx)
	w.must(err)
	return tx
}

// setBack runs a statement without triggers, as a restore changes rows.
func (w *offlineWorld) setBack(sql string, args ...any) {
	w.t.Helper()
	w.exec(`SET session_replication_role = replica`)
	w.exec(sql, args...)
	w.exec(`SET session_replication_role = origin`)
}

// newEpochs counts the log lines of new epochs with a reason.
func (w *offlineWorld) newEpochs(reason string) int {
	return strings.Count(w.log.String(), `reason="`+reason+`"`)
}

// TestOfflineLateCommit: a transaction that commits after a later one was
// read is delayed, not lost; also a new text against a location inserted
// at the same time, in both orders. Counter-proofs: use the next
// transaction id instead of the oldest open one as the end of a page
// (OfflineFeedState); spread the text entry over the locations when
// writing.
func TestOfflineLateCommit(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	_, workBox := w.imap(alice, "work")
	one, two := w.save(inbox, 1), w.save(inbox, 2)
	c := w.client(alice.ID)
	sha := w.copyOf(one).SHA256
	const flag = `UPDATE message_locations SET flags = '{x}' WHERE id = $1`
	insert := `INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid)
		SELECT message_sha256, store_id, $2, 1, $3 FROM message_locations WHERE id = $1`

	for _, x := range []struct {
		name        string
		early, late string // early gets its transaction id first and commits last
		earlyArgs   []any
		lateArgs    []any
	}{
		{"two locations", flag, flag, []any{one}, []any{two}},
		{"a text before the location", `UPDATE messages SET index_version = 1 WHERE sha256 = $1`, insert, []any{sha}, []any{one, workBox.ID, 901}},
		{"a location before the text", insert, `UPDATE messages SET index_version = 2 WHERE sha256 = $1`, []any{one, workBox.ID, 902}, []any{sha}},
	} {
		t.Run(x.name, func(t *testing.T) {
			w.settled()
			tx := w.begin()
			if _, err := tx.Exec(w.ctx, x.early, x.earlyArgs...); err != nil {
				t.Fatal(err)
			}
			w.exec(x.late, x.lateArgs...)
			p, err := w.feed.Changes(w.ctx, c.user, c.device, c.cursor)
			w.must(err)
			c.take(p)
			w.must(tx.Commit(w.ctx))
			c.sync()
			c.check()
		})
	}
	// The text is written before the location commits, so its transaction
	// does not see the location, and commits after the device read it.
	t.Run("a text beside the location, read in between", func(t *testing.T) {
		w.settled()
		loc, text := w.begin(), w.begin()
		if _, err := loc.Exec(w.ctx, insert, one, workBox.ID, 903); err != nil {
			t.Fatal(err)
		}
		if _, err := text.Exec(w.ctx, `UPDATE messages SET index_version = 1 WHERE sha256 = $1`, sha); err != nil {
			t.Fatal(err)
		}
		w.must(loc.Commit(w.ctx))
		// Other tests' transactions may hold the location back: wait for
		// it, up to the open text.
		waitForRow(t, w.c, make(chan error), "the location below the oldest open transaction", `SELECT count(*) FROM offline_changes c
			JOIN message_locations l ON l.id = c.location_id WHERE l.uid = 903 AND c.xid < pg_snapshot_xmin(pg_current_snapshot())`)
		p, err := w.feed.Changes(w.ctx, c.user, c.device, c.cursor)
		w.must(err)
		if len(p.Locations) != 1 {
			t.Fatalf("read in between: %+v, want the new location", p)
		}
		c.take(p)
		w.must(text.Commit(w.ctx))
		c.sync()
		c.check()
	})
	if c.resyncs != 0 {
		t.Fatal("synced again")
	}
}

// TestOfflinePages: a page ends after the entries it may hold or read,
// never inside one, and says so; entries of others in the same store are
// skipped, those of another group's store are not read. Counter-proofs:
// cut the location ids of an entry at the limit; read the text entries of
// every store.
func TestOfflinePages(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	g, err := w.st.CreateGroupWith(w.ctx, "other", false)
	w.must(err)
	alice, bob, carol := w.user("alice"), w.user("bob"), w.userIn("carol", g.ID)
	mail, inbox := w.imap(alice, "mail")
	archive := w.folder(mail.ID, "Archive")
	_, bobBox := w.imap(bob, "bobs")
	_, carolBox := w.imap(carol, "carols")
	locs := []int64{w.save(inbox, 1), w.save(archive, 1), w.save(inbox, 2), w.save(archive, 2)}
	var bobs, carols []store.MessageKey
	for n := range 6 {
		bobs = append(bobs, w.copyOf(w.save(bobBox, 10+n)))
		carols = append(carols, w.copyOf(w.save(carolBox, 10+n)))
	}
	c := w.client(alice.ID)
	w.feed.SetLimits(1, 3)
	touch := func(ks ...store.MessageKey) {
		for _, k := range ks {
			w.exec(`UPDATE messages SET index_version = index_version % 2 + 1 WHERE store_id = $1 AND sha256 = $2`, k.Store, k.SHA256)
		}
	}
	w.exec(`UPDATE messages SET index_version = 1`)
	c.sync()

	// Two entries of two locations each, on pages of one entry.
	touch(w.copyOf(locs[0]), w.copyOf(locs[2]))
	if p := c.next(); len(p.Locations) != 2 || !p.More {
		t.Fatalf("first page: %d locations, more %v", len(p.Locations), p.More)
	}
	if p := c.next(); len(p.Locations) != 2 || p.More {
		t.Fatalf("second page: %d locations, more %v", len(p.Locations), p.More)
	}
	c.check()

	// Another customer group's texts are in stores that are not read.
	touch(carols...)
	if p := c.next(); p.More || len(p.Locations) != 0 {
		t.Fatalf("texts of another group: %+v", p)
	}
	// Six texts of bob in the shared store, then one of alice: at most
	// three are read per request.
	touch(bobs...)
	touch(w.copyOf(locs[0]))
	for i := range 2 {
		if p := c.next(); !p.More || len(p.Locations) != 0 {
			t.Fatalf("page %d of bob's texts: more %v, %d locations", i, p.More, len(p.Locations))
		}
	}
	if p := c.next(); p.More || len(p.Locations) != 2 {
		t.Fatalf("after bob's texts: more %v, %d locations", p.More, len(p.Locations))
	}
	c.check()
	c.unchanged()
}

// TestOfflineTextBound: a page that stops reading text entries at the scan
// limit must not pass the last one it read, also when it is full of
// location entries from behind it: the next page starts at its position,
// and a text entry between the two would be lost for good. Counter-proof:
// take the location entries after the bound too (add in readPage).
func TestOfflineTextBound(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice, bob := w.user("alice"), w.user("bob")
	_, inbox := w.imap(alice, "mail")
	_, bobBox := w.imap(bob, "bobs")
	mine := w.save(inbox, 1)
	copies := []store.MessageKey{}
	for n := range 3 {
		copies = append(copies, w.copyOf(w.save(bobBox, 10+n)))
	}
	w.exec(`UPDATE messages SET index_version = 1`)
	c := w.client(alice.ID)
	before := c.locs[mine].Text
	// Three text entries of bob's copies, then alice's own, which the scan
	// limit leaves out, then more of her locations than a page holds.
	w.feed.SetLimits(2, 3)
	for _, k := range append(copies, w.copyOf(mine)) {
		w.exec(`UPDATE messages SET index_version = 2 WHERE store_id = $1 AND sha256 = $2`, k.Store, k.SHA256)
	}
	for n := range 4 {
		w.save(inbox, 20+n)
	}
	c.sync()
	if c.locs[mine].Text == before {
		t.Error("the change of the own text was lost")
	}
	c.check()
}

// TestOfflineEntriesOnce: the feed looks the locations of a message up once
// per page and names them at its first entry alone, over all steps; the other
// entries count for the page all the same. The first step reads one entry
// more than a page holds, so that a full page needs no second one.
// Counter-proofs, in messageEntries: start the first step with pageSize; ask
// for every key; keep located per step; give the ids at every entry; skip
// the entries without ids.
func TestOfflineEntriesOnce(t *testing.T) {
	entry := func(sha string, ids ...int64) store.FeedEntry { return store.FeedEntry{SHA: sha, IDs: ids} }
	a, b, other := entry("a", 1, 2), entry("b", 3), entry("other")
	repeat := func(n int, e store.FeedEntry) []store.FeedEntry { return slices.Repeat([]store.FeedEntry{e}, n) }
	for _, x := range []struct {
		name       string
		log        []store.FeedEntry
		steps      []int
		asked      []string
		first      map[int][]int64 // the locations by the entry that has them
		count, end int
	}{
		{"a full page", repeat(9, a), []int{4}, []string{"a"}, map[int][]int64{0: {1, 2}}, 4, 4},
		{"two messages", []store.FeedEntry{a, b, a, b, a}, []int{4}, []string{"a", "b"}, map[int][]int64{0: {1, 2}, 1: {3}}, 4, 4},
		{"over steps", slices.Concat(repeat(1, a), repeat(9, other), repeat(2, a), repeat(1, b)), []int{4, 26}, []string{"a", "other", "b"},
			map[int][]int64{0: {1, 2}, 3: {3}}, 4, 0},
		{"others alone", repeat(40, other), []int{4, 26}, []string{"other"}, nil, 0, 30},
	} {
		t.Run(x.name, func(t *testing.T) {
			f := (&store.Store{}).OfflineFeed(nil, nil)
			f.SetLimits(3, 30)
			var steps []int
			var asked []string
			ids, end, err := f.MessageEntries(x.log, func(n int) { steps = append(steps, n) }, func(shas []string) { asked = append(asked, shas...) })
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(steps, x.steps) || !slices.Equal(asked, x.asked) {
				t.Errorf("steps %v, looked up %v, want %v and %v", steps, asked, x.steps, x.asked)
			}
			if len(ids) != x.count || end != int64(x.end) {
				t.Errorf("%d entries to %d, want %d to %d", len(ids), end, x.count, x.end)
			}
			for i, of := range ids {
				if !slices.Equal(of, x.first[i]) {
					t.Errorf("entry %d has the locations %v, want %v", i, of, x.first[i])
				}
			}
		})
	}
}

// TestOfflineTextOnce: a page asks once for the locations of a copy, whatever
// its entries are about, and an attachment text concerns only the locations
// that show it. Counter-proofs: in locate of textEntries, ask for each key;
// use ids for both kinds.
func TestOfflineTextOnce(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	shows, hides := w.save(inbox, 1), w.save(inbox, 1)
	w.exec(`UPDATE message_locations SET attachment_text_ok = (id = $1)`, shows)
	copied := w.copyOf(shows)
	c := w.client(alice.ID)
	entries := func(kinds ...int) {
		for _, k := range kinds {
			w.exec(`INSERT INTO offline_changes (kind, store_id, sha256) VALUES ($1, $2, $3)`, k, copied.Store, copied.SHA256)
		}
	}
	var asked [][]string
	st, err := store.Open(w.ctx, w.url, store.WithQueryStartArgsHook(func(sql string, args []any) {
		if !strings.HasPrefix(sql, "-- name: OfflineTextLocations ") {
			return
		}
		for _, a := range args {
			if shas, ok := a.([]string); ok {
				asked = append(asked, shas)
			}
		}
	}))
	w.must(err)
	t.Cleanup(st.Close)
	w.feed = w.feedOf(st)
	entries(3, 3, 3)
	c.changed(shows)
	entries(3, 2, 2, 3)
	c.changed(shows, hides)
	if want := [][]string{{copied.SHA256}, {copied.SHA256}}; !reflect.DeepEqual(asked, want) {
		t.Errorf("looked up %v, want %v", asked, want)
	}
}

// TestOfflineCursorRefused: the answers for a cursor that cannot be
// continued, in the order device, epoch, position. Counter-proof of the
// order: look at the position before device and epoch, and the other
// device's cursor, or the old epoch's, sets a new epoch for all.
func TestOfflineCursorRefused(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	_, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	c, second, other := w.client(alice.ID), w.client(alice.ID), w.client(bob.ID)
	epoch := w.epoch()
	same := func(what string) {
		t.Helper()
		if w.epoch() != epoch {
			t.Fatalf("%s: a new epoch for every device", what)
		}
	}

	if len(c.cursor) != len(w.feed.CursorAt(c.cursor, 1, 0)) || len(c.cursor) != len(w.feed.CursorAt(c.cursor, 1<<62, 1<<62)) {
		t.Fatal("the length of a cursor depends on its position")
	}
	c.resync("not a cursor", "x")
	c.resync("changed", "A"+c.cursor[1:]+"A")
	w.key = bytes.Repeat([]byte{8}, 32)
	foreign := w.newFeed()
	if _, err := foreign.Changes(w.ctx, c.user, c.device, c.cursor); !errors.Is(err, store.ErrResyncRequired) {
		t.Fatalf("another secret key: %v", err)
	}
	same("cursors that do not open")

	// The second device is far ahead of the first one's position.
	ahead := w.feed.CursorAt(second.cursor, 1<<62, 0)
	c.resync("another device's cursor", ahead)
	same("another device's cursor, ahead of this one's position")
	if _, err := w.feed.Changes(w.ctx, bob.ID, c.device, c.cursor); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a device of another user: %v", err)
	}
	same("a device of another user")
	c.unchanged()

	// A cursor of an old epoch, ahead of the device's position.
	stale := w.feed.CursorAt(c.cursor, 1<<62, 0)
	w.must(w.st.NewOfflineEpoch(w.ctx, slog.New(slog.NewTextHandler(w.log, nil)), store.EpochReset))
	if w.epoch() == epoch || w.newEpochs(store.EpochReset) != 1 {
		t.Fatalf("no new epoch, or no log line: %s", w.log)
	}
	epoch = w.epoch()
	c.resync("the old epoch", stale)
	same("a cursor of the old epoch")
	other.sync()
	c.sync()
	c.check()
	if c.locs[loc].ID != loc || c.resyncs != 1 || other.resyncs != 1 {
		t.Fatalf("after the reset: %v, resyncs %d and %d", c.locs, c.resyncs, other.resyncs)
	}
	same("the next checks")
	if s := w.log.String(); strings.Contains(s, c.cursor) || strings.Contains(s, epoch) {
		t.Fatalf("the log names a cursor or the epoch: %s", s)
	}
}

// TestOfflineSetBack: a cursor ahead of the database, as after a volume
// snapshot, sets one new epoch and keeps the log; the envelopes of a
// message whose revision comes again have other values. Counter-proofs:
// answer without a new epoch; leave the epoch out of the envelope value;
// accept a device row without a position.
func TestOfflineSetBack(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	jour := w.journal(alice, "journal")
	rec, err := w.receive(jour.ID, 1, "a@example.com")
	w.must(err)
	c, second := w.client(alice.ID), w.client(alice.ID)
	w.exec(`CREATE TABLE backup AS SELECT * FROM envelopes`)
	position := w.str(`SELECT feed_xid FROM devices WHERE id = $1`, c.device)
	_, err = w.receive(jour.ID, 1, "b@example.com")
	w.must(err)
	c.changed(rec)
	withB, epoch := c.locs[rec].Envelope, w.epoch()

	// Back to the backup; then another recipient, at the same revision.
	w.setBack(`UPDATE envelopes e SET rcpt_to = b.rcpt_to, rcpt_text = b.rcpt_text, addr_keys = b.addr_keys, revision = b.revision FROM backup b`)
	w.setBack(`UPDATE devices SET feed_xid = $1::text::xid8 WHERE id = $2`, position, c.device)
	_, err = w.receive(jour.ID, 1, "c@example.com")
	w.must(err)
	if v := w.str(`SELECT revision FROM envelopes`); v != "1" {
		t.Fatalf("revision %s, want the one of the envelope with b", v)
	}
	entries := w.str(`SELECT count(*) FROM offline_changes`)
	c.resync("ahead of the database", c.cursor)
	if w.epoch() == epoch || w.newEpochs(store.EpochDatabaseSetBack) != 1 {
		t.Fatalf("no new epoch, or no log line: %s", w.log)
	}
	if n := w.str(`SELECT count(*) FROM offline_changes`); n != entries {
		t.Fatalf("%s entries, want %s", n, entries)
	}
	epoch = w.epoch()
	c.resync("the same cursor again", c.cursor)
	c.sync()
	second.sync()
	w.envState = map[string]string{}
	c.check()
	second.check()
	if w.epoch() != epoch || w.newEpochs(store.EpochDatabaseSetBack) != 1 || second.resyncs != 1 {
		t.Fatal("more than one new epoch")
	}
	if c.locs[rec].Envelope == withB {
		t.Fatal("the envelope with c has the value of the one with b")
	}

	// The location's ID and revision for another message.
	value := c.locs[rec].Envelope
	other := offlineMeta(2).SHA256
	w.setBack(`UPDATE messages SET sha256 = $1`, other)
	w.setBack(`UPDATE message_locations SET message_sha256 = $1`, other)
	if l := c.walk(jour.ID)[rec]; l.SHA256 != other || l.Envelope == value {
		t.Fatalf("another message at the same ID: %+v", l)
	}

	// The device's ID given out again, to another sign-in: no position.
	w.setBack(`UPDATE devices SET feed_xid = NULL, feed_epoch = NULL WHERE id = $1`, second.device)
	second.resync("a device without a position", second.cursor)
	if w.epoch() == epoch {
		t.Fatal("a device without a position set no new epoch")
	}
	epoch = w.epoch()
	// Ahead of the transaction counter, whatever the row says.
	second.sync()
	w.setBack(`UPDATE devices SET feed_xid = (2::numeric ^ 62)::text::xid8 WHERE id = $1`, second.device)
	second.resync("ahead of the counter", w.feed.CursorAt(second.cursor, 1<<61, 0))
	if w.epoch() == epoch {
		t.Fatal("a cursor ahead of the counter set no new epoch")
	}
}

// TestOfflineOverlap: two checks of one device at the same time do not
// look like a database set back: the position in its row only rises.
// Counter-proof: write the last position instead of the highest.
func TestOfflineOverlap(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	c := w.client(alice.ID)
	epoch, start := w.epoch(), c.cursor
	// The first check has read; the second one starts and ends.
	var second store.OfflinePage
	w.feed.SetBeforePosition(func() {
		w.feed.SetBeforePosition(nil)
		w.save(inbox, 1)
		w.settled()
		var err error
		second, err = w.feed.Changes(w.ctx, c.user, c.device, start)
		w.must(err)
	})
	first, err := w.feed.Changes(w.ctx, c.user, c.device, start)
	w.must(err)
	x1, _ := w.feed.CursorPosition(first.Cursor)
	x2, _ := w.feed.CursorPosition(second.Cursor)
	if x2 <= x1 || len(second.Locations) != 1 {
		t.Fatalf("positions %d and %d, %d locations", x1, x2, len(second.Locations))
	}
	for _, cur := range []string{second.Cursor, first.Cursor, start} {
		if _, err := w.feed.Changes(w.ctx, c.user, c.device, cur); err != nil {
			t.Fatalf("continue: %v", err)
		}
	}
	if w.epoch() != epoch {
		t.Fatal("a new epoch")
	}
}

// TestOfflineEpochDuringCheck: a check that read before a new epoch gets
// ErrResyncRequired and leaves the device's new position alone, so the
// next check with the cursor of the new epoch works and sets no epoch of
// its own. Counter-proof: write the position whatever the epoch is.
func TestOfflineEpochDuringCheck(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	w.imap(alice, "mail")
	c := w.client(alice.ID)
	reading, release := make(chan struct{}), make(chan struct{})
	held := w.newFeed()
	held.SetBeforePosition(func() { close(reading); <-release })
	done := make(chan error, 1)
	go func() {
		_, err := held.Changes(w.ctx, c.user, c.device, c.cursor)
		done <- err
	}()
	<-reading
	w.must(w.st.NewOfflineEpoch(w.ctx, slog.New(slog.DiscardHandler), store.EpochReset))
	epoch := w.epoch()
	p, err := w.feed.Changes(w.ctx, c.user, c.device, "")
	w.must(err)
	close(release)
	if err := <-done; !errors.Is(err, store.ErrResyncRequired) {
		t.Errorf("the held check: %v, want ErrResyncRequired", err)
	}
	if _, err := w.feed.Changes(w.ctx, c.user, c.device, p.Cursor); err != nil {
		t.Errorf("the cursor of the new epoch: %v", err)
	}
	if w.epoch() != epoch {
		t.Error("the next check set another epoch")
	}
}

// TestOfflineEpochDuringLock: a check waits for the device's row while a
// new epoch is set and another check writes its position there. It must
// not put the old epoch back, or the device's next check would look like a
// database that was set back. Counter-proof: drop LockDeviceFeed from
// savePosition: the update then sees the epoch of before its wait.
func TestOfflineEpochDuringLock(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	w.imap(alice, "mail")
	c := w.client(alice.ID)
	tx := w.begin()
	if _, err := tx.Exec(w.ctx, `SELECT 1 FROM devices WHERE id = $1 FOR UPDATE`, c.device); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.feed.Changes(w.ctx, c.user, c.device, c.cursor)
		done <- err
	}()
	waitForLockWait(t, w.c, done)
	w.must(w.st.NewOfflineEpoch(w.ctx, slog.New(slog.DiscardHandler), store.EpochReset))
	if _, err := tx.Exec(w.ctx, `UPDATE devices SET feed_epoch = (SELECT epoch FROM offline_feed), feed_xid = pg_current_xact_id()
		WHERE id = $1`, c.device); err != nil {
		t.Fatal(err)
	}
	w.must(tx.Commit(w.ctx))
	if err := <-done; !errors.Is(err, store.ErrResyncRequired) {
		t.Errorf("the check from before the new epoch: %v", err)
	}
	if w.str(`SELECT (SELECT feed_epoch FROM devices WHERE id = $1) = (SELECT epoch FROM offline_feed)`, c.device) != "true" {
		t.Error("the old epoch was put back")
	}
}

// TestOfflineWalkAfter: a walk reads each location once over pages, and
// its after value belongs to an epoch, a device and an account; the device
// is the user's. Counter-proofs: leave the epoch out of the comparison; go on
// without a row of the device in Walk.
func TestOfflineWalkAfter(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	work, _ := w.imap(alice, "work")
	archive := w.folder(mail.ID, "Archive")
	for n := range 5 {
		w.save(inbox, n)
		w.save(archive, n)
	}
	w.must(w.st.ResetFolder(w.ctx, inbox.ID, 2))
	inbox.UIDValidity = 2
	w.save(inbox, 1)
	c := w.client(alice.ID)
	w.feed.SetLimits(2, 100)
	if n := len(c.walk(mail.ID)); n != 11 {
		t.Fatalf("a walk of %d locations, want 11", n)
	}
	p, err := w.feed.Walk(w.ctx, c.user, c.device, mail.ID, "")
	w.must(err)
	refused := func(what string, device, account int64, after string) {
		t.Helper()
		if _, err := w.feed.Walk(w.ctx, c.user, device, account, after); !errors.Is(err, store.ErrResyncRequired) {
			t.Errorf("%s: %v", what, err)
		}
	}
	bob := w.user("bob")
	if _, err := w.feed.Walk(w.ctx, c.user, w.device(bob.ID), mail.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a device of another user: %v", err)
	}
	refused("another account", c.device, work.ID, p.After)
	refused("another device", w.device(alice.ID), mail.ID, p.After)
	refused("a cursor", c.device, mail.ID, c.cursor)
	refused("invented", c.device, mail.ID, "x")
	if _, err := w.feed.Walk(w.ctx, c.user, c.device, mail.ID, p.After); err != nil {
		t.Fatal(err)
	}
	w.must(w.st.NewOfflineEpoch(w.ctx, slog.New(slog.DiscardHandler), store.EpochReset))
	refused("the old epoch", c.device, mail.ID, p.After)
}

// TestOfflineOtherDatabase: a dump loaded by hand into another database of
// the same server has another identity, and its log, horizon and
// positions lie ahead of the new transaction counter. CheckOfflineIdentity
// sets a new epoch once; the cursors after it work. Counter-proofs: leave
// the OID out of offline_feed_identity; keep the horizon in
// ResetOfflineFeed; keep the log.
func TestOfflineOtherDatabase(t *testing.T) {
	from, w := newOfflineWorld(t), newOfflineWorld(t)
	log := slog.New(slog.NewTextHandler(w.log, nil))
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	c := w.client(alice.ID)
	if set, err := w.st.CheckOfflineIdentity(w.ctx, log); set || err != nil {
		t.Fatalf("the same database: %v %v", set, err)
	}
	c.unchanged()
	// What the dump brings along.
	w.exec(`UPDATE offline_feed SET identity = $1, horizon = '1000000000000'`, from.str(`SELECT identity FROM offline_feed`))
	w.exec(`INSERT INTO offline_changes (xid, kind, account_id, location_id) VALUES ('1000000000000', 1, $1, 77)`, inbox.AccountID)
	w.exec(`UPDATE devices SET feed_xid = '1000000000001'`)
	epoch := w.epoch()
	if set, err := w.st.CheckOfflineIdentity(w.ctx, log); !set || err != nil {
		t.Fatalf("another database: %v %v", set, err)
	}
	if w.epoch() == epoch || w.newEpochs(store.EpochOtherDatabase) != 1 {
		t.Fatalf("no new epoch, or no log line: %s", w.log)
	}
	if n := w.str(`SELECT count(*) FROM offline_changes`); n != "0" {
		t.Fatalf("%s entries of the other database left", n)
	}
	if set, err := w.st.CheckOfflineIdentity(w.ctx, log); set || err != nil {
		t.Fatalf("checked again: %v %v", set, err)
	}
	c.sync()
	if c.resyncs != 1 {
		t.Fatalf("%d resyncs, want 1", c.resyncs)
	}
	loc := w.save(inbox, 1)
	c.changed(loc)
	if id := w.str(`SELECT identity FROM offline_feed`); id != w.str(`SELECT system_identifier || '/' || (SELECT oid FROM pg_database WHERE datname = current_database()) FROM pg_control_system()`) {
		t.Fatalf("identity %s", id)
	}
}

// TestOfflinePrune: entries go after 70 days, in batches, and the horizon
// rises with them: a cursor inside a pruned part is refused, one of a
// user without changes is not. Entries at or above the oldest open
// transaction stay. Counter-proofs: return the last entry as the position
// at the end of the feed; accept a cursor at the horizon; prune whatever
// is open; raise the horizon outside the transaction.
func TestOfflinePrune(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	w.save(inbox, 9)
	idle, c := w.client(bob.ID), w.client(alice.ID)
	c.sync()
	before := c.cursor
	// Three entries of one transaction, and one of a later one.
	w.exec(`INSERT INTO offline_changes (kind, account_id, location_id) SELECT 1, $1, n FROM generate_series(1001, 1003) n`, mail.ID)
	split := w.str(`SELECT max(xid::text::bigint) FROM offline_changes`)
	w.exec(`INSERT INTO offline_changes (kind, account_id, location_id) VALUES (1, $1, 1004)`, mail.ID)
	idle.sync()
	c.sync()
	xid, err := strconv.ParseUint(split, 10, 64)
	w.must(err)

	prune := func(batch int32, batches int, want int64) {
		t.Helper()
		if n, err := w.st.PruneOfflineBatches(w.ctx, batch, batches); err != nil || n != want {
			t.Fatalf("pruned %d %v, want %d", n, err, want)
		}
	}
	prune(100, 0, 0)
	w.exec(`UPDATE offline_changes SET at = now() - interval '69 days'`)
	w.settled()
	prune(100, 0, 0)
	w.exec(`UPDATE offline_changes SET at = now() - interval '71 days' WHERE location_id < 1004 AND location_id > 1000`)
	w.settled()

	// Two of the transaction's three entries. The horizon rises in the
	// same transaction, or nothing goes.
	w.exec(`ALTER TABLE offline_feed ADD CONSTRAINT stop CHECK (horizon = '0')`)
	if _, err := w.st.PruneOfflineBatches(w.ctx, 2, 1); sqlStateOf(err) != "23514" {
		t.Fatalf("prune with a horizon that cannot rise: %v", err)
	}
	if n := w.str(`SELECT count(*) FROM offline_changes WHERE location_id BETWEEN 1001 AND 1003`); n != "3" {
		t.Fatalf("%s of 3 entries left without a horizon", n)
	}
	w.exec(`ALTER TABLE offline_feed DROP CONSTRAINT stop`)
	prune(2, 1, 2)
	if h := w.str(`SELECT horizon FROM offline_feed`); h != split {
		t.Fatalf("horizon %s, want %s", h, split)
	}
	epoch := w.epoch()
	c.resync("before the pruned entries", before)
	last := w.str(`SELECT max(id) FROM offline_changes WHERE xid = $1::text::xid8`, split)
	id, err := strconv.ParseInt(last, 10, 64)
	w.must(err)
	c.resync("inside a transaction pruned in part", w.feed.CursorAt(c.cursor, xid, id-1))
	if w.epoch() != epoch {
		t.Fatal("a pruned cursor set a new epoch")
	}
	if p, err := w.feed.Changes(w.ctx, c.user, c.device, w.feed.CursorAt(c.cursor, xid+1, 0)); err != nil || !slices.Equal(p.Removed, []int64{1004}) {
		t.Fatalf("right after the horizon: %+v %v", p, err)
	}

	// An open transaction holds back what is newer than it.
	tx := w.begin()
	if _, err := tx.Exec(w.ctx, `SELECT pg_current_xact_id()`); err != nil {
		t.Fatal(err)
	}
	w.exec(`INSERT INTO offline_changes (kind, account_id, location_id, at) VALUES (1, $1, 1005, now() - interval '71 days')`, mail.ID)
	if _, err := w.st.PruneOfflineChanges(w.ctx); err != nil {
		t.Fatal(err)
	}
	if n := w.str(`SELECT count(*) FROM offline_changes WHERE location_id = 1005`); n != "1" {
		t.Fatal("pruned above an open transaction")
	}
	w.must(tx.Rollback(w.ctx))
	w.settled()
	w.exec(`UPDATE offline_changes SET at = now() - interval '71 days'`)
	w.settled()
	idle.sync()
	c.sync()
	if n, err := w.st.PruneOfflineChanges(w.ctx); err != nil || n == 0 {
		t.Fatalf("pruned %d %v", n, err)
	}
	if n := w.str(`SELECT count(*) FROM offline_changes`); n != "0" {
		t.Fatalf("%s entries left", n)
	}
	idle.unchanged()
	c.changed()
	if idle.resyncs != 0 || c.resyncs != 0 {
		t.Fatalf("synced again: %d and %d", idle.resyncs, c.resyncs)
	}
}

// TestOfflinePageSnapshot: a page reads in one snapshot. Its cursor was
// checked against the horizon, then the entries behind it are pruned: the
// page still has them, and does not pass over them without a word.
// Counter-proof: read the page READ COMMITTED (offlineSnapshot); it is
// empty then, and its cursor is behind the change.
func TestOfflinePageSnapshot(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	c := w.client(alice.ID)
	w.exec(`UPDATE message_locations SET flags = '{x}' WHERE id = $1`, loc)
	w.exec(`UPDATE offline_changes SET at = now() - interval '71 days'`)
	w.settled()

	// The page has read the feed's state and waits for the folders.
	hold := w.begin()
	_, err := hold.Exec(w.ctx, `LOCK TABLE folders IN ACCESS EXCLUSIVE MODE`)
	w.must(err)
	var p store.OfflinePage
	done := make(chan error, 1)
	go func() {
		var err error
		p, err = w.feed.Changes(w.ctx, c.user, c.device, c.cursor)
		done <- err
	}()
	waitForLockWait(t, w.c, done)
	if n, err := w.st.PruneOfflineChanges(w.ctx); err != nil || n == 0 {
		t.Fatalf("pruned %d %v", n, err)
	}
	w.must(hold.Rollback(w.ctx))
	w.must(<-done)
	if len(p.Locations) != 1 || p.Locations[0].ID != loc {
		t.Fatalf("the page lost the change that was pruned while it was read: %+v", p)
	}
	c.take(p)
	c.check()
}

// TestOfflinePruneWaits: a pruning takes the feed's row before it touches
// the log, as a new epoch does. While another holds the row, the old
// entries are free, and once that one has emptied the log and reset the
// horizon, the pruning finds nothing and leaves the horizon at 0.
// Counter-proof: prune without LockOfflineFeed; the entries are locked
// then, and the two wait for each other.
func TestOfflinePruneWaits(t *testing.T) {
	w := newOfflineWorld(t)
	_, inbox := w.imap(w.user("alice"), "mail")
	w.save(inbox, 1)
	w.exec(`UPDATE offline_changes SET at = now() - interval '71 days'`)
	w.settled()

	epoch := w.begin()
	_, err := epoch.Exec(w.ctx, `SELECT 1 FROM offline_feed FOR UPDATE`)
	w.must(err)
	type result struct {
		n   int64
		err error
	}
	done, waits := make(chan result, 1), make(chan error, 1)
	go func() {
		n, err := w.st.PruneOfflineChanges(w.ctx)
		waits <- err
		done <- result{n, err}
	}()
	waitForLockWait(t, w.c, waits)
	if _, err := epoch.Exec(w.ctx, `SELECT 1 FROM offline_changes FOR UPDATE NOWAIT`); err != nil {
		t.Fatalf("the pruning holds entries while it waits for the feed's row: %v", err)
	}
	_, err = epoch.Exec(w.ctx, `DELETE FROM offline_changes`)
	w.must(err)
	_, err = epoch.Exec(w.ctx, `UPDATE offline_feed SET epoch = gen_random_uuid(), horizon = '0'`)
	w.must(err)
	w.must(epoch.Commit(w.ctx))
	if r := <-done; r.err != nil || r.n != 0 {
		t.Fatalf("pruned %d %v after a new epoch", r.n, r.err)
	}
	if h := w.str(`SELECT horizon FROM offline_feed`); h != "0" {
		t.Fatalf("horizon %s after a new epoch", h)
	}
}

// TestOfflineFeedWaiting: the age of the oldest change behind an open
// transaction, for a location, a text and a user's own tags; 0 without an open one.
// Counter-proofs: leave out the condition on the transaction (an old entry
// that is not held back counts); leave out a part of the query.
func TestOfflineFeedWaiting(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	k := w.copyOf(w.save(inbox, 1))
	w.exec(`UPDATE offline_changes SET at = now() - interval '3 days'`)
	w.settled()
	waiting := func() time.Duration {
		t.Helper()
		d, err := w.st.OfflineFeedWaiting(w.ctx)
		w.must(err)
		return d
	}
	if d := waiting(); d != 0 {
		t.Fatalf("%v without an open transaction", d)
	}
	for _, x := range []struct {
		name, insert string
		args         []any
	}{
		{"location", `INSERT INTO offline_changes (kind, account_id, location_id, at) VALUES (1, $1, 1, now() - interval '2 hours')`, []any{mail.ID}},
		{"text", `INSERT INTO offline_changes (kind, store_id, sha256, at) VALUES (2, $1, $2, now() - interval '2 hours')`, []any{k.Store, k.SHA256}},
		{"tags", `INSERT INTO offline_changes (kind, user_id, sha256, at) VALUES (4, $1, $2, now() - interval '2 hours')`, []any{alice.ID, k.SHA256}},
	} {
		open := w.begin()
		_, err := open.Exec(w.ctx, `SELECT pg_current_xact_id()`)
		w.must(err)
		w.exec(x.insert, x.args...)
		if d := waiting(); d < 2*time.Hour || d > 24*time.Hour {
			t.Errorf("%s: waiting for %v, want 2 hours", x.name, d)
		}
		w.must(open.Rollback(w.ctx))
		w.settled()
		if d := waiting(); d != 0 {
			t.Errorf("%s: %v after the transaction ended", x.name, d)
		}
	}
}

// TestOfflineMigration: the migration waits for an open save (messages,
// then message_locations) and does not deadlock with it, rewrites no
// table, and its Down removes everything. Counter-proof: lock
// message_locations before messages.
func TestOfflineMigration(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	storetest.DownAbove(t, w.st, 59)
	left := w.str(`SELECT count(*) FROM (SELECT proname FROM pg_proc WHERE proname LIKE 'offline%'
		UNION ALL SELECT relname FROM pg_class WHERE relname LIKE 'offline%'
		UNION ALL SELECT tgname FROM pg_trigger WHERE tgname LIKE '%offline%'
		UNION ALL SELECT attname FROM pg_attribute WHERE NOT attisdropped AND
			(attname IN ('no_offline_copies', 'offline_copy', 'revision') OR attname LIKE 'feed!_%' ESCAPE '!')
			AND attrelid::regclass::text IN ('devices', 'device_authorizations', 'customer_groups', 'envelopes')) x`)
	if left != "0" {
		t.Fatalf("Down left %s objects", left)
	}
	const files = `SELECT string_agg(relname || relfilenode, ',' ORDER BY relname) FROM pg_class WHERE relname IN
		('messages', 'message_locations', 'attachment_texts', 'attachment_index_state', 'envelopes', 'customer_groups', 'devices', 'device_authorizations')`
	before := w.str(files)
	k, sid := offlineMeta(2), w.copyOf(loc).Store
	tx := w.begin()
	// The save has not touched message_locations yet.
	if _, err := tx.Exec(w.ctx, `INSERT INTO messages (sha256, store_id, size, stored_path) VALUES ($1, $2, 1, 'p')`, k.SHA256, sid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := w.st.Migrate(w.ctx); done <- err }()
	waitForLockWait(t, w.c, done)
	if _, err := tx.Exec(w.ctx, `INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid)
		SELECT $2, store_id, folder_id, 1, 900 FROM message_locations WHERE id = $1`, loc, k.SHA256); err != nil {
		t.Fatalf("the open save: %v", err)
	}
	w.must(tx.Commit(w.ctx))
	w.must(<-done)
	if after := w.str(files); after != before {
		t.Fatalf("rewritten: %s, was %s", after, before)
	}
	c := w.client(alice.ID)
	c.check()
	if len(c.locs) != 2 {
		t.Fatal(fmt.Sprint("locations ", c.locs))
	}
}
