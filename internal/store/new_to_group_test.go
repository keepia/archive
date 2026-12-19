package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The save per message store (#35, part 2; formerly the work for a
// message new to the customer group, #539 part 3).

// storeFixture is a retention fixture with a deduplicating group S (carol
// and dave) and a group N that keeps storage separate (erin); alice and
// bob have no group.
type storeFixture struct {
	*retentionFixture
	carol, dave, erin *store.User
}

func newStoreFixture(t *testing.T) *storeFixture {
	t.Helper()
	f := &storeFixture{retentionFixture: newRetentionFixture(t)}
	group := func(name string, deduplicate bool) int64 {
		g, err := f.st.CreateGroupWith(f.ctx, name, deduplicate)
		if err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	user := func(name string, group int64) *store.User {
		u, err := f.st.CreateUserInGroup(f.ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: group})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	s, n := group("S", true), group("N", false)
	f.carol, f.dave, f.erin = user("carol", s), user("dave", s), user("erin", n)
	return f
}

// storeOf returns the store the folder's account writes into.
func (f *storeFixture) storeOf(fo *store.Folder) int64 {
	f.t.Helper()
	id, err := f.st.AccountStoreID(f.ctx, fo.AccountID)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// TestStoreLookup: the lookup that sync, fill and SMTP ask before a save
// answers for the account's store only: accounts of a deduplicating group
// share the group's store, every other account has its own, and a copy in
// another store never counts.
func TestStoreLookup(t *testing.T) {
	f := newStoreFixture(t)
	aliceInbox := f.folder(f.alice, "work", "INBOX")
	aliceOther := f.folder(f.alice, "work", "Archive")
	bobInbox := f.folder(f.bob, "bob", "INBOX")
	carolInbox := f.folder(f.carol, "carol", "INBOX")
	daveInbox := f.folder(f.dave, "dave", "INBOX")
	erinInbox := f.folder(f.erin, "erin", "INBOX")
	erinOther := f.folder(f.erin, "second", "INBOX")
	if f.storeOf(carolInbox) != f.storeOf(daveInbox) || f.storeOf(erinInbox) == f.storeOf(erinOther) ||
		f.storeOf(aliceInbox) == f.storeOf(bobInbox) || f.storeOf(aliceInbox) != f.storeOf(aliceOther) {
		t.Fatal("stores are not as the settings say")
	}
	m, n := hashOf('m'), hashOf('n')
	f.save(aliceOther, m, "m", old, old)
	f.save(carolInbox, n, "n", old, old)
	f.save(erinInbox, n, "n", old, old)

	for _, c := range []struct {
		name  string
		fo    *store.Folder
		sha   string
		known bool
	}{
		{"the account itself, in another folder", aliceInbox, m, true},
		{"an account without a group, for another one's message", bobInbox, m, false},
		{"another account of the deduplicating group", daveInbox, n, true},
		{"an account of the deduplicating group, for another store's message", carolInbox, m, false},
		{"another account of a group that keeps storage separate", erinOther, n, false},
		{"a message nobody holds", aliceInbox, hashOf('x'), false},
	} {
		got, ok, err := f.st.NewLookup(c.fo.AccountID).Find(f.ctx, c.sha)
		s := f.storeOf(c.fo)
		if err != nil || !ok || got.Known != c.known || got.Account != s || got.Row != s {
			t.Errorf("%s: %+v %v %v, want known=%v in store %d", c.name, got, ok, err, c.known, s)
		}
	}
	// A gone account finds nothing; the save then fails as without the
	// lookup.
	if got, ok, err := f.st.NewLookup(1<<40).Find(f.ctx, m); err != nil || ok {
		t.Errorf("gone account: %+v %v %v", got, ok, err)
	}
}

// TestSaveBatchKnownWithParsedFields: a Known meta with the fields parsed
// (BuildMeta with full, ./archivum import) goes to InsertMessage with those
// fields; the existing row of the store stays byte-equal and the location
// is stored.
func TestSaveBatchKnownWithParsedFields(t *testing.T) {
	f := newStoreFixture(t)
	carolInbox := f.folder(f.carol, "carol", "INBOX")
	daveInbox := f.folder(f.dave, "dave", "INBOX")
	m := hashOf('m')
	f.save(carolInbox, m, "first subject", old, old)
	row := func() string {
		t.Helper()
		var s string
		if err := f.st.QueryRowForTest(f.ctx, `SELECT to_jsonb(m)::text FROM messages m WHERE sha256 = $1`, m).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := row()
	s := f.storeOf(daveInbox)
	meta := store.MessageMeta{
		SHA256: m, Size: 1, StoredPath: "x", Known: true, Subject: "other subject", From: "a@example.com", SentAt: old,
		IndexData: store.IndexData{BodyText: "other body", HasAttachment: true, AttachmentNames: []string{"x.pdf"}},
		Lookup:    &store.LookupResult{Account: s, Row: s, Known: true},
	}
	f.uid++
	res, err := f.st.SaveBatch(f.ctx, daveInbox.ID, f.uid, []store.MessageMeta{meta}, []store.Location{{FolderID: daveInbox.ID, UID: f.uid, InternalDate: *old}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 1 || f.locationsIn(daveInbox, m) != 1 {
		t.Errorf("save %+v, locations %d", res, f.locationsIn(daveInbox, m))
	}
	if after := row(); after != before {
		t.Errorf("row changed:\n before %s\n after  %s", before, after)
	}
}

// locationsIn counts the message's locations in the folder.
func (f *storeFixture) locationsIn(fo *store.Folder, sha string) int {
	f.t.Helper()
	var n int
	if err := f.st.QueryRowForTest(f.ctx, `SELECT count(*) FROM message_locations WHERE folder_id = $1 AND message_sha256 = $2`, fo.ID, sha).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// TestInsertConflictComputesGeneratedColumns is a probe of PostgreSQL that
// part 3 relies on: INSERT ... ON CONFLICT DO NOTHING computes the stored
// generated columns of the new row before it finds the conflict, so that
// an insert of a known message with its parsed fields computes the search
// vector (messages.search) as an insert of a new one does, and then
// writes nothing. The generated column calls a function that raises a
// NOTICE; the conflicting insert must deliver it. It runs on the
// PostgreSQL of CI.
func TestInsertConflictComputesGeneratedColumns(t *testing.T) {
	cfg, err := pgx.ParseConfig(storetest.NewUnmigrated(t))
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu      sync.Mutex
		notices []string
	)
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		mu.Lock()
		defer mu.Unlock()
		notices = append(notices, n.Message)
	}
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `
CREATE FUNCTION pg_temp.probe_vector(t text) RETURNS tsvector LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
    RAISE NOTICE 'computed %', t;
    RETURN to_tsvector('simple', t);
END $$;
CREATE TEMP TABLE probe (k int PRIMARY KEY, body text,
    search tsvector GENERATED ALWAYS AS (pg_temp.probe_vector(coalesce(body, ''))) STORED);`); err != nil {
		t.Fatal(err)
	}
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := notices
		notices = nil
		return got
	}
	insert := func(body string) int64 {
		t.Helper()
		tag, err := conn.Exec(ctx, `INSERT INTO probe (k, body) VALUES (1, $1) ON CONFLICT (k) DO NOTHING`, body)
		if err != nil {
			t.Fatal(err)
		}
		return tag.RowsAffected()
	}
	if n := insert("first"); n != 1 {
		t.Fatalf("first insert: %d rows", n)
	}
	if got := take(); len(got) != 1 || got[0] != "computed first" {
		t.Fatalf("notices of the first insert: %q", got)
	}
	if n := insert("second"); n != 0 {
		t.Fatalf("conflicting insert: %d rows", n)
	}
	if got := take(); len(got) != 1 || got[0] != "computed second" {
		t.Errorf("the conflicting insert did not compute the generated column: notices %q", got)
	}
	var body string
	if err := conn.QueryRow(ctx, `SELECT body FROM probe WHERE k = 1`).Scan(&body); err != nil || body != "first" {
		t.Errorf("row after the conflict: %q %v", body, err)
	}
}

// TestSaveRefusesChangedStore: a save whose message was looked up for
// another store than the account writes into now stores nothing and
// returns ErrStoreChanged; with the account's store it is stored. A known
// message whose row is gone by the save (the insert writes it) is refused
// too: the redo parses it (vanished row). Messages without a lookup
// (tests, tools) are not checked.
func TestSaveRefusesChangedStore(t *testing.T) {
	f := newStoreFixture(t)
	inbox := f.folder(f.alice, "work", "INBOX")
	s := f.storeOf(inbox)
	other := store.LookupResult{Account: s + 1000, Row: s + 1000}
	own := store.LookupResult{Account: s, Row: s}
	save := func(sha string, find *store.LookupResult, known bool) error {
		f.uid++
		_, err := f.st.SaveBatch(f.ctx, inbox.ID, f.uid, []store.MessageMeta{{SHA256: sha, Size: 1, StoredPath: "x", Known: known, Lookup: find}},
			[]store.Location{{FolderID: inbox.ID, UID: f.uid}})
		return err
	}
	count := func(sha string) int {
		t.Helper()
		var n int
		if err := f.st.QueryRowForTest(f.ctx, `SELECT count(*) FROM messages WHERE sha256 = $1`, sha).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := save(hashOf('m'), &other, false); !errors.Is(err, store.ErrStoreChanged) {
		t.Fatalf("stale store: %v, want ErrStoreChanged", err)
	}
	if n := f.locationsIn(inbox, hashOf('m')); n != 0 || count(hashOf('m')) != 0 {
		t.Errorf("stored after the refusal: %d locations", n)
	}
	if err := save(hashOf('m'), &own, false); err != nil || f.locationsIn(inbox, hashOf('m')) != 1 {
		t.Fatalf("the account's store: %v", err)
	}
	if err := save(hashOf('n'), nil, false); err != nil {
		t.Fatalf("without a lookup: %v", err)
	}
	// Vanished row: looked up as known, no row by the save.
	known := store.LookupResult{Account: s, Row: s, Known: true}
	if err := save(hashOf('v'), &known, true); !errors.Is(err, store.ErrStoreChanged) {
		t.Fatalf("vanished row: %v, want ErrStoreChanged", err)
	}
	if n := count(hashOf('v')); n != 0 {
		t.Errorf("vanished row: %d rows stored", n)
	}

	// An SMTP delivery: the same checks.
	journal := &store.Account{Name: "journal", Enabled: true, OwnerID: &f.alice.ID}
	if err := f.st.CreateSMTPAccount(f.ctx, journal, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	js, err := f.st.AccountStoreID(f.ctx, journal.ID)
	if err != nil {
		t.Fatal(err)
	}
	env := store.Envelope{MailFrom: "a@example.com", RcptTo: []string{"journal@archive.test"}, ReceivedAt: time.Now(), HELO: "mx"}
	meta := store.MessageMeta{SHA256: hashOf('s'), Size: 1, StoredPath: "x", Lookup: &other}
	if _, err := f.st.ReceiveMessage(f.ctx, journal.ID, meta, env, func() bool { return true }); !errors.Is(err, store.ErrStoreChanged) {
		t.Fatalf("delivery with a stale store: %v", err)
	}
	meta.Known, meta.Lookup = true, &store.LookupResult{Account: js, Row: js, Known: true}
	if _, err := f.st.ReceiveMessage(f.ctx, journal.ID, meta, env, func() bool { return true }); !errors.Is(err, store.ErrStoreChanged) {
		t.Fatalf("delivery of a vanished row: %v", err)
	}
	meta.Known, meta.Lookup = false, &store.LookupResult{Account: js, Row: js}
	if _, err := f.st.ReceiveMessage(f.ctx, journal.ID, meta, env, func() bool { return true }); err != nil {
		t.Fatalf("delivery: %v", err)
	}
}

// TestSaveAndMoveConcurrently: saves with a store lookup and moves of the
// own-store account between a deduplicating group and no group, at the
// same time, never deadlock (no 40P01) and never refuse: a move keeps the
// account's store in part 2, so every save and every move commits.
func TestSaveAndMoveConcurrently(t *testing.T) {
	f := newStoreFixture(t)
	inbox := f.folder(f.alice, "work", "INBOX")
	const rounds = 30
	var wg sync.WaitGroup
	moveErrs := make(chan error, rounds)
	wg.Add(1)
	go func() {
		defer wg.Done()
		owners := []int64{f.carol.ID, f.alice.ID}
		for i := range rounds {
			a, err := f.st.GetAccount(f.ctx, inbox.AccountID)
			if err == nil {
				err = f.st.SetAccountOwner(f.ctx, a.Ref(), owners[i%2], true)
			}
			moveErrs <- err
		}
	}()
	saveErrs := make(chan error, rounds)
	wg.Add(1)
	go func() {
		defer wg.Done()
		l := f.st.NewLookup(inbox.AccountID)
		for i := range rounds {
			sha := fmt.Sprintf("%064x", i+1)
			find, _, err := l.Find(f.ctx, sha)
			if err != nil {
				saveErrs <- err
				continue
			}
			_, err = f.st.SaveBatch(f.ctx, inbox.ID, uint32(i+1), //nolint:gosec // small
				[]store.MessageMeta{{SHA256: sha, Size: 1, StoredPath: "x", Lookup: &find}},
				[]store.Location{{FolderID: inbox.ID, UID: uint32(i + 1)}}) //nolint:gosec // small
			saveErrs <- err
		}
	}()
	wg.Wait()
	close(moveErrs)
	close(saveErrs)
	for err := range moveErrs {
		if err != nil {
			t.Errorf("move: %v", err)
		}
	}
	for err := range saveErrs {
		if err != nil {
			t.Errorf("save: %v", err)
		}
	}
	if shared, err := f.st.StoreSharing(f.ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %v %v", shared, err)
	}
}
