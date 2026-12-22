package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// walkFixture: the messages a and b from 2010 in alice's "work" and bob's
// "bob", both with an attachment and a 1-year rule; bob's copies are in
// his store s. want is every copy, in the order of the keys.
type walkFixture struct {
	*retentionFixture
	c    *pgx.Conn
	s    int64
	want []store.MessageKey
}

func newWalkFixture(t *testing.T) *walkFixture {
	t.Helper()
	f := &walkFixture{retentionFixture: newRetentionFixtureStores(t, false)}
	work := f.folder(f.alice, "work", "INBOX")
	bobs := f.folder(f.bob, "bob", "INBOX")
	for _, fo := range []*store.Folder{work, bobs} {
		f.rule(fo, "", 1)
		f.save(fo, hashOf('a'), "a", old, old)
		f.save(fo, hashOf('b'), "b", old, old)
	}
	f.c = connect(t, f.url)
	if _, err := f.c.Exec(f.ctx, `UPDATE messages SET has_attachment = true`); err != nil {
		t.Fatal(err)
	}
	storetest.Upgraded(t, f.url)
	f.s = storetest.SplitToStore(t, f.url, bobs.AccountID, hashOf('a'), hashOf('b'))
	f.want = []store.MessageKey{
		store.LegacyKey(hashOf('a')), storetest.Key(f.s, hashOf('a')),
		store.LegacyKey(hashOf('b')), storetest.Key(f.s, hashOf('b')),
	}
	return f
}

// walk pages through a walker one key at a time, from the zero cursor;
// page returns the keys of the page after the cursor.
func walk(t *testing.T, page func(after store.MessageKey) []store.MessageKey) []store.MessageKey {
	t.Helper()
	var got []store.MessageKey
	after := store.MessageKey{}
	for range 10 {
		keys := page(after)
		if len(keys) > 1 {
			t.Fatalf("page of %d with a limit of 1", len(keys))
		}
		if len(keys) == 0 {
			return got
		}
		got = append(got, keys...)
		after = keys[0]
	}
	t.Fatalf("no end after %v", got)
	return nil
}

func (f *walkFixture) jobKeys() []string {
	f.t.Helper()
	rows, err := f.c.Query(f.ctx, `SELECT key FROM jobs WHERE kind = $1 ORDER BY message_sha256, store_id`, store.JobAttachmentText)
	if err != nil {
		f.t.Fatal(err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return keys
}

func (f *walkFixture) wantJobKeys() []string {
	keys := make([]string, len(f.want))
	for i, k := range f.want {
		keys[i] = store.MessageJobKey(k)
	}
	return keys
}

// TestWalkersReturnEveryCopy: every batch walker returns both copies of a
// hash with a page size of 1 (#35). Counter-proofs: compare the cursor by
// the hash alone in ListMessagesAfter (maintenance.sql, "sha256 >
// @after"), and its walk skips the second copy of a and of b; the same in
// ListAttachmentTextRepair (attachments.sql), and the repair queues only
// store 0's copies.
func TestWalkersReturnEveryCopy(t *testing.T) {
	f := newWalkFixture(t)
	check := func(what string, got []store.MessageKey) {
		t.Helper()
		if !slices.Equal(got, f.want) {
			t.Errorf("%s walks %v, want %v", what, got, f.want)
		}
	}

	// verify's row walk.
	check("ListMessagesAfter", walk(t, func(after store.MessageKey) []store.MessageKey {
		rows, err := f.st.ListMessagesAfter(f.ctx, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		var keys []store.MessageKey
		for _, r := range rows {
			keys = append(keys, r.Key())
		}
		return keys
	}))

	// reindex.
	if _, err := f.c.Exec(f.ctx, `UPDATE messages SET index_version = 0`); err != nil {
		t.Fatal(err)
	}
	check("ListUnindexed", walk(t, func(after store.MessageKey) []store.MessageKey {
		rows, err := f.st.ListUnindexed(f.ctx, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		var keys []store.MessageKey
		for _, r := range rows {
			keys = append(keys, r.Key())
		}
		return keys
	}))

	// A deletion run's candidates.
	run := f.propose()
	check("PendingCandidates", walk(t, func(after store.MessageKey) []store.MessageKey {
		keys, err := f.st.PendingCandidates(f.ctx, run.ID, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}))
	if err := f.st.CancelDeletionRun(f.ctx, run.ID); err != nil {
		t.Fatal(err)
	}

	// Due file removals, all due at the same time.
	due := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	for _, k := range f.want {
		if err := f.st.ScheduleBlobRemoval(f.ctx, k, due); err != nil {
			t.Fatal(err)
		}
	}
	afterDue := time.Time{}
	check("DueBlobRemovals", walk(t, func(after store.MessageKey) []store.MessageKey {
		rows, err := f.st.DueBlobRemovals(f.ctx, afterDue, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		var keys []store.MessageKey
		for _, r := range rows {
			keys = append(keys, store.MessageKey{Store: r.Store, SHA256: r.SHA256})
			afterDue = r.DueAt
		}
		return keys
	}))

	// The attachment backfill queues a job per copy.
	var cur store.AttachmentCursor
	walked := 0
	for range 10 {
		n, next, err := f.st.EnqueueAttachmentBackfill(f.ctx, cur, 1)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		walked += n
		cur = next
	}
	if got := f.jobKeys(); walked != 4 || !slices.Equal(got, f.wantJobKeys()) {
		t.Errorf("backfill walked %d and queued %v, want %v", walked, got, f.wantJobKeys())
	}

	// The pending pass of the repair queues every copy that is done but
	// whose locations do not show the text, without a job.
	for _, sql := range []string{
		`DELETE FROM jobs`,
		fmt.Sprintf(`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT store_id, sha256, %[1]d FROM messages
			ON CONFLICT (message_sha256, store_id) DO UPDATE SET version = %[1]d`, store.AttachmentIndexVersion),
		`UPDATE message_locations SET attachment_text_ok = false`,
	} {
		if _, err := f.c.Exec(f.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	defer store.SetRepairQueueBatch(1)()
	res, err := f.st.RepairAttachmentText(f.ctx)
	if got := f.jobKeys(); err != nil || res.Queued != 4 || !slices.Equal(got, f.wantJobKeys()) {
		t.Errorf("repair queued %d (%v), jobs %v, want %v", res.Queued, err, got, f.wantJobKeys())
	}
}

// TestConvertLegacyFillEveryCopy: the conversion of a fill from before
// #112 walks the copies by (hash, store) over two stores, with a batch of
// 1. Since #35 part 2 one account never has locations on two copies of a
// hash (the location trigger refuses it), so the walk meets one copy per
// hash. Counter-proof: compare the cursor of ConvertLegacyFillBatch by the
// store alone (fills.sql, "l.store_id > p.after_store"), and message 2,
// in store 0 after message 1 in store s, is not converted.
func TestConvertLegacyFillEveryCopy(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	a := createSMTPAccount(t, st, nil, "journal", "archive@example.com")
	f := newFill(a, "alice@example.com")
	if err := st.CreateFill(ctx, f, seal); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "UPDATE smtp_fills SET folder_prefix = 'alice' WHERE id = $1", f.ID); err != nil {
		t.Fatal(err)
	}
	f, _ = st.GetFill(ctx, f.ID)
	inbox, err := st.FillFolder(ctx, f, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := st.FillFolder(ctx, f, "Sent")
	if err != nil {
		t.Fatal(err)
	}
	saveFilled(t, st, inbox, receivedMeta(1), receivedMeta(2))
	saveFilled(t, st, sent, receivedMeta(1))
	if err := st.FinishFill(ctx, f.ID, store.FillOK, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFillRecurring(ctx, f.ID, nil, nil, seal); err != nil {
		t.Fatal(err)
	}
	// As after the upgrade, then message 1 gets a copy in the account's
	// store (its INBOX and Sent locations move there); message 2 stays in
	// store 0, held. Walked by (hash, store): (1, s), then (2, 0).
	h1, h2 := receivedMeta(1).SHA256, receivedMeta(2).SHA256
	storetest.Upgraded(t, url)
	s := storetest.SplitToStore(t, url, a.ID, h1)
	defer store.SetConvertBatch(1)()
	f, _ = st.GetFill(ctx, f.ID)
	n, err := st.ConvertLegacyFill(ctx, f)
	if err != nil || n != 2 {
		t.Fatalf("converted %d, %v", n, err)
	}
	rows, err := conn.Query(ctx, `SELECT l.store_id, l.message_sha256 FROM message_locations l JOIN folders fo ON fo.id = l.folder_id
		WHERE fo.account_id = $1 AND fo.name = $2 ORDER BY l.uid`, a.ID, store.SMTPFolder)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (store.MessageKey, error) {
		var k store.MessageKey
		err := r.Scan(&k.Store, &k.SHA256)
		return k, err
	})
	want := []store.MessageKey{storetest.Key(s, h1), store.LegacyKey(h2)}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("journal locations %v (%v), want %v", got, err, want)
	}
}
