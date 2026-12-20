package archive_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store"
)

// The work of a save per message store (#35, part 2): a message that the
// account's store does not hold is parsed, its file is written into that
// store and its parsed fields go to the insert, whatever other stores
// hold; within the store nothing is parsed. Accounts of a group that
// deduplicates share the group's store; every other account has its own.

// groupRaw has an attachment, so that the parse shows in has_attachment.
const groupRaw = "Message-ID: <grant@example.com>\r\nFrom: a@example.com\r\nSubject: Foerderbescheid\r\n" +
	"Date: Fri, 5 Mar 2010 10:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
	"--b\r\nContent-Type: text/plain\r\n\r\nDer Bescheid liegt bei.\r\n" +
	"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"Bescheid.pdf\"\r\n\r\nJVBE\r\n--b--\r\n"

func groupSHA() string {
	sum := sha256.Sum256([]byte(groupRaw))
	return hex.EncodeToString(sum[:])
}

// probed is what an insert into messages got: the subject (empty for
// NULL) and has_attachment.
type probed struct {
	sha, subject string
	attachment   bool
}

// insertProbe records every insert into messages with a BEFORE INSERT
// trigger, also one that ON CONFLICT DO NOTHING then discards: what the
// save passed to InsertMessage.
type insertProbe struct {
	t    *testing.T
	conn *pgx.Conn
}

func newInsertProbe(t *testing.T, dbURL string) *insertProbe {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	if _, err := conn.Exec(ctx, `
CREATE TABLE test_insert_probe (sha256 text, subject text, has_attachment boolean);
CREATE FUNCTION test_insert_probe() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO test_insert_probe (sha256, subject, has_attachment) VALUES (NEW.sha256, NEW.subject, NEW.has_attachment);
    RETURN NEW;
END $$;
CREATE TRIGGER test_insert_probe BEFORE INSERT ON messages FOR EACH ROW EXECUTE FUNCTION test_insert_probe();`); err != nil {
		t.Fatal(err)
	}
	return &insertProbe{t: t, conn: conn}
}

// take returns the inserts recorded since the last call.
func (p *insertProbe) take() []probed {
	p.t.Helper()
	ctx := context.Background()
	rows, err := p.conn.Query(ctx, `DELETE FROM test_insert_probe RETURNING sha256, coalesce(subject, ''), has_attachment`)
	if err != nil {
		p.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (probed, error) {
		var x probed
		err := r.Scan(&x.sha, &x.subject, &x.attachment)
		return x, err
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return got
}

// tempSyncs records the hashes whose temporary file a blob store
// synchronized (blobstore.OnTempSync).
type tempSyncs struct {
	mu     sync.Mutex
	hashes []string
}

func recordTempSyncs(t *testing.T, blobs *blobstore.Store) *tempSyncs {
	r := &tempSyncs{}
	blobs.OnTempSync(func(hash string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.hashes = append(r.hashes, hash)
	})
	t.Cleanup(func() { blobs.OnTempSync(nil) })
	return r
}

// take returns the hashes recorded since the last call.
func (r *tempSyncs) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.hashes
	r.hashes = nil
	return got
}

// expect checks that exactly one insert of groupRaw was recorded, parsed
// or not, and, with syncs, that its temporary file was synchronized
// exactly when it was parsed.
func (p *insertProbe) expect(step string, parsed bool, syncs ...*tempSyncs) {
	p.t.Helper()
	for _, r := range syncs {
		if got := r.take(); len(got) != map[bool]int{true: 1, false: 0}[parsed] {
			p.t.Errorf("%s: temporary file synchronized for %v, want parsed=%v", step, got, parsed)
		}
	}
	want := probed{sha: groupSHA()}
	if parsed {
		want.subject, want.attachment = "Foerderbescheid", true
	}
	if got := p.take(); len(got) != 1 || got[0] != want {
		p.t.Errorf("%s: inserts %+v, want [%+v]", step, got, want)
	}
}

// TestNewToStoreWork: alice (deduplicating group A) syncs M first, new to
// the archive. Bob's sync and fill (group A, its store holds M) parse and
// synchronize nothing. Carol's sync (deduplicating group B) and a fill
// into dave's journal (group C, storage kept separate) parse M,
// synchronize the temporary file and pass the fields to the insert, as
// for a new message, and each writes its own file. An account without an
// owner has its own store too.
func TestNewToStoreWork(t *testing.T) {
	at := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	alice := imapmemserver.NewUser("alice@example.com", "secret")
	imaptest.CreateMailboxes(t, alice, "INBOX")
	imaptest.AppendAt(t, alice, "INBOX", []byte(groupRaw), at)
	f := newFixture(t, alice)
	probe := newInsertProbe(t, f.dbURL)
	synced := recordTempSyncs(t, f.blobs)

	group := func(name string, deduplicate bool) *store.Group {
		t.Helper()
		g, err := f.store.CreateGroupWith(f.ctx, name, deduplicate)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	a, b, c := group("A", true), group("B", true), group("C", false)
	user := func(name string, g *store.Group) *store.User {
		t.Helper()
		u, err := f.store.CreateUserInGroup(f.ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	userA, bob, carol, dave := user("alice", a), user("bob", a), user("carol", b), user("dave", c)
	files := map[int64]bool{}
	saved := func(acc *store.Account) {
		t.Helper()
		s, err := f.store.AccountStoreID(f.ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !f.blobs.ExistsIn(s, groupSHA()) {
			t.Errorf("%s: no file in its store %d", acc.Name, s)
		}
		files[s] = true
	}
	sync := func(name string, owner *store.User) {
		t.Helper()
		acc := &store.Account{Name: name, Host: f.host, Port: f.port, TLSMode: store.TLSModeNone, Username: "alice@example.com", Enabled: true}
		if owner != nil {
			acc.OwnerID = &owner.ID
		}
		seal := func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "secret") }
		if err := f.store.CreateAccountSealed(f.ctx, acc, seal); err != nil {
			t.Fatal(err)
		}
		if r := f.syncer.SyncAccount(f.ctx, acc); r.Err != nil || r.New != 1 {
			t.Fatalf("sync %s: %+v", name, r)
		}
		saved(acc)
	}
	fill := func(owner *store.User, addr string) {
		t.Helper()
		j := &store.Account{Name: "journal", Enabled: true, OwnerID: &owner.ID}
		if err := f.store.CreateSMTPAccount(f.ctx, j, []string{addr}); err != nil {
			t.Fatal(err)
		}
		got, err := f.filler().Run(f.ctx, f.createFill(j, "secret").ID)
		if err != nil {
			t.Fatal(err)
		}
		if c := folderOf(got, "INBOX").Counts; c.Imported != 1 {
			t.Fatalf("fill for %s: %+v", owner.Name, c)
		}
		saved(j)
	}

	sync("work", userA)
	probe.expect("alice's sync, new to the archive", true, synced)
	sync("bob", bob)
	probe.expect("bob's sync, group A's store holds M", false, synced)
	sync("carol", carol)
	probe.expect("carol's sync, new to group B's store", true, synced)
	fill(bob, "bob@archive.local")
	probe.expect("bob's fill, group A's store holds M", false, synced)
	fill(dave, "dave@archive.local")
	probe.expect("dave's fill, new to its own store", true, synced)
	sync("erin", nil)
	probe.expect("the sync of an account without an owner, new to its own store", true, synced)
	if len(files) != 4 || f.blobs.ExistsIn(store.LegacyStore, groupSHA()) {
		t.Errorf("files in stores %v, want 4 stores and none in the legacy store", files)
	}
	if shared, err := f.store.StoreSharing(f.ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %+v %v, want none", shared, err)
	}
}

// TestImportAlwaysFullWork: ./archivum import does the full work whatever the
// store holds (#539, decision 6848822508 point 4): a second import
// account without an owner parses M again, and so does an import into the
// journal folder of a second smtp account of a deduplicating group, whose
// store holds M through the first.
func TestImportAlwaysFullWork(t *testing.T) {
	f := newFixture(t)
	probe := newInsertProbe(t, f.dbURL)
	importInto := func(name string) {
		t.Helper()
		dir := t.TempDir()
		writeEML(t, dir, map[string]string{"export/1.eml": groupRaw}, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
		acc := &store.Account{Kind: store.KindImport, Name: name}
		if err := f.store.CreateAccount(f.ctx, acc); err != nil {
			t.Fatal(err)
		}
		folders, _, err := archive.ImportFolders("eml", dir, "")
		if err != nil {
			t.Fatal(err)
		}
		im := &archive.Importer{Store: f.store, Blobs: f.blobs, Logger: quiet}
		if res, err := im.Import(f.ctx, acc, folders); err != nil || res.Total().New != 1 {
			t.Fatalf("import %s: %v %+v", name, err, res)
		}
	}
	importInto("first")
	probe.expect("first import", true)
	importInto("second")
	probe.expect("second import", true)

	// An import into the journal folders of two smtp accounts of one
	// group: the second parses M too.
	g, err := f.store.CreateGroupWith(f.ctx, "shared", true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := f.store.CreateUserInGroup(f.ctx, store.NewUser{Name: "alice", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	journalInto := func(name string) {
		t.Helper()
		acc := &store.Account{Name: name, Enabled: true, OwnerID: &owner.ID}
		if err := f.store.CreateSMTPAccount(f.ctx, acc, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
		imp := &store.SMTPImport{AccountID: acc.ID, Label: "piler", Format: "eml", Source: "/import/piler"}
		if err := f.store.CreateSMTPImport(f.ctx, imp); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		writeEML(t, dir, map[string]string{"1.eml": groupRaw}, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
		folders, _, err := archive.JournalImportFolders("eml", dir)
		if err != nil {
			t.Fatal(err)
		}
		im := &archive.Importer{Store: f.store, Blobs: f.blobs, Logger: quiet}
		if res, err := im.ImportJournal(f.ctx, acc, imp, folders); err != nil || res.Total().New != 1 {
			t.Fatalf("journal import %s: %v %+v", name, err, res)
		}
	}
	journalInto("journal-1")
	probe.expect("first journal import", true)
	journalInto("journal-2")
	probe.expect("second journal import, the group's store holds M", true)
	if keys, err := f.store.MessageCopies(f.ctx, groupSHA()); err != nil || len(keys) != 3 {
		t.Errorf("copies %v %v, want one per import account and one of the group", keys, err)
	}
	if shared, err := f.store.StoreSharing(f.ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %+v %v, want none", shared, err)
	}
}

// TestBuildMetaKnown: for a message the account's store holds, BuildMeta
// parses headers and body only with full, and keeps Known either way, so
// the row is not written again; for another account's own store the same
// bytes are new.
func TestBuildMetaKnown(t *testing.T) {
	f := newFixture(t)
	account := func(name string) (*store.Account, *store.Folder) {
		t.Helper()
		acc := &store.Account{Kind: store.KindImport, Name: name}
		if err := f.store.CreateAccount(f.ctx, acc); err != nil {
			t.Fatal(err)
		}
		folder, err := f.store.GetOrCreateFolder(f.ctx, acc.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		return acc, folder
	}
	first, folder := account("first")
	second, _ := account("second")
	put := func(acc *store.Account) archive.Stored {
		t.Helper()
		s, err := archive.PutFor(f.ctx, f.blobs, strings.NewReader(groupRaw), f.store.NewLookup(acc.ID))
		if err != nil || s.Find == nil {
			t.Fatalf("put: %+v %v", s, err)
		}
		return s
	}
	meta, err := archive.BuildMeta(f.blobs, put(first), false)
	if err != nil || meta.Known || meta.Subject != "Foerderbescheid" {
		t.Fatalf("new to the archive: %+v %v", meta, err)
	}
	if _, err := f.store.SaveBatch(f.ctx, folder.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: folder.ID, UID: 1}}); err != nil {
		t.Fatal(err)
	}

	again := put(first)
	same, err := archive.BuildMeta(f.blobs, again, false)
	if err != nil || !same.Known || same.Subject != "" || same.BodyText != "" || same.HasAttachment || again.Created {
		t.Errorf("known, the store holds it: %+v %v", same, err)
	}
	full, err := archive.BuildMeta(f.blobs, again, true)
	if err != nil || !full.Known || full.Subject != "Foerderbescheid" || full.MessageID != "grant@example.com" ||
		!strings.Contains(full.BodyText, "Bescheid liegt bei") || !full.HasAttachment ||
		len(full.AttachmentNames) != 1 || full.AttachmentNames[0] != "Bescheid.pdf" || full.SentAt == nil {
		t.Errorf("known, full work: %+v %v", full, err)
	}
	other := put(second)
	if m, err := archive.BuildMeta(f.blobs, other, false); err != nil || m.Known || m.Subject != "Foerderbescheid" ||
		!other.Created || other.Blob.Store == again.Blob.Store {
		t.Errorf("another account's store: %+v %+v %v", other, m, err)
	}
}

// moveFixture is a sync fixture with alice (no group) and carol
// (deduplicating group B); carol's account holds groupRaw (M), and the
// IMAP server has M and then N (another message nobody holds) in
// alice@example.com's INBOX.
type moveFixture struct {
	*fixture
	probe        *insertProbe
	alice, carol *store.User
	m, n         string
}

var secondRaw = strings.Replace(groupRaw, "Message-ID: <grant@", "Message-ID: <second@", 1)

func newMoveFixture(t *testing.T) *moveFixture {
	t.Helper()
	at := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	mailbox := imapmemserver.NewUser("alice@example.com", "secret")
	imaptest.CreateMailboxes(t, mailbox, "INBOX")
	imaptest.AppendAt(t, mailbox, "INBOX", []byte(groupRaw), at)
	imaptest.AppendAt(t, mailbox, "INBOX", []byte(secondRaw), at.Add(time.Minute))
	mf := &moveFixture{fixture: newFixture(t, mailbox)}
	f := mf.fixture
	var err error
	if mf.alice, err = f.store.CreateUser(f.ctx, "alice", "h", false); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.CreateGroupWith(f.ctx, "B", true)
	if err != nil {
		t.Fatal(err)
	}
	if mf.carol, err = f.store.CreateUserInGroup(f.ctx, store.NewUser{Name: "carol", PasswordHash: "h", GroupID: b.ID}); err != nil {
		t.Fatal(err)
	}
	kept := &store.Account{Name: "kept", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, OwnerID: &mf.carol.ID}
	if err := f.store.CreateAccount(f.ctx, kept); err != nil {
		t.Fatal(err)
	}
	inbox, err := f.store.GetOrCreateFolder(f.ctx, kept.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	meta, err := archive.PutMeta(f.ctx, f.store, f.blobs, strings.NewReader(groupRaw), kept.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SaveBatch(f.ctx, inbox.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: inbox.ID, UID: 1}}); err != nil {
		t.Fatal(err)
	}
	mf.m = meta.SHA256
	sum := sha256.Sum256([]byte(secondRaw))
	mf.n = hex.EncodeToString(sum[:])
	mf.probe = newInsertProbe(t, f.dbURL)
	return mf
}

// onFirstTempSync runs fn once, at the first temporary-file sync of the
// blob store from now on: between a message's store lookup and the save
// of its batch. It returns the number of temporary-file syncs so far.
func (mf *moveFixture) onFirstTempSync(fn func() error) func() int {
	var (
		mu    sync.Mutex
		n     int
		moved error
	)
	mf.blobs.OnTempSync(func(string) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if first {
			moved = fn()
		}
	})
	mf.t.Cleanup(func() { mf.blobs.OnTempSync(nil) })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		if moved != nil {
			mf.t.Errorf("the move: %v", moved)
		}
		return n
	}
}

// moveTo gives the account to owner, in another group.
func (mf *moveFixture) moveTo(id int64, owner *store.User) error {
	a, err := mf.store.GetAccount(mf.ctx, id)
	if err != nil {
		return err
	}
	return mf.store.SetAccountOwner(mf.ctx, a.Ref(), owner.ID, true)
}

// expectKept checks that the account still writes into its own store,
// which holds M and N, each inserted once and parsed (new to that store).
func (mf *moveFixture) expectKept(step string, id, own int64) {
	mf.t.Helper()
	if now, err := mf.store.AccountStoreID(mf.ctx, id); err != nil || now != own {
		mf.t.Errorf("%s: store %d (%v), want %d", step, now, err, own)
	}
	got := map[string]probed{}
	for _, p := range mf.probe.take() {
		got[p.sha] = p
	}
	want := map[string]probed{
		mf.m: {sha: mf.m, subject: "Foerderbescheid", attachment: true},
		mf.n: {sha: mf.n, subject: "Foerderbescheid", attachment: true},
	}
	if len(got) != 2 || got[mf.m] != want[mf.m] || got[mf.n] != want[mf.n] {
		mf.t.Errorf("%s: inserts %+v, want %+v", step, got, want)
	}
	for _, sha := range []string{mf.m, mf.n} {
		if !mf.blobs.ExistsIn(own, sha) {
			mf.t.Errorf("%s: no file of %s in store %d", step, sha, own)
		}
	}
}

// TestMoveDuringSyncKeepsStore: alice's account (its own store) moves to
// carol's deduplicating group B after M's lookup and before the save of
// M's batch. A move never changes an account's store in part 2 (#35):
// the save is not refused, and M and N go into the account's own store
// with the work of a new message, although group B's store holds M.
func TestMoveDuringSyncKeepsStore(t *testing.T) {
	mf := newMoveFixture(t)
	f := mf.fixture
	f.syncer.BatchSize = 1
	a := &store.Account{Name: "work", Host: f.host, Port: f.port, TLSMode: store.TLSModeNone, Username: "alice@example.com", Enabled: true, OwnerID: &mf.alice.ID}
	seal := func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "secret") }
	if err := f.store.CreateAccountSealed(f.ctx, a, seal); err != nil {
		t.Fatal(err)
	}
	own, err := f.store.AccountStoreID(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	syncs := mf.onFirstTempSync(func() error { return mf.moveTo(a.ID, mf.carol) })
	if r := f.syncer.SyncAccount(f.ctx, a); r.Err != nil || r.New != 2 {
		t.Fatalf("sync: %+v", r)
	}
	// M's lookup and N's, no redo.
	if n := syncs(); n != 2 {
		t.Errorf("temporary files synchronized %d times, want 2", n)
	}
	mf.expectKept("sync", a.ID, own)
}

// TestMoveDuringFillKeepsStore: the same through a fill into an smtp
// account of alice that moves to carol's group during the batch.
func TestMoveDuringFillKeepsStore(t *testing.T) {
	mf := newMoveFixture(t)
	f := mf.fixture
	j := &store.Account{Name: "journal", Enabled: true, OwnerID: &mf.alice.ID}
	if err := f.store.CreateSMTPAccount(f.ctx, j, []string{"alice@archive.local"}); err != nil {
		t.Fatal(err)
	}
	own, err := f.store.AccountStoreID(f.ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	syncs := mf.onFirstTempSync(func() error { return mf.moveTo(j.ID, mf.carol) })
	got, err := f.filler().Run(f.ctx, f.createFill(j, "secret").ID)
	if err != nil {
		t.Fatal(err)
	}
	if c := folderOf(got, "INBOX").Counts; c.Imported != 2 {
		t.Fatalf("fill: %+v", c)
	}
	if n := syncs(); n != 2 {
		t.Errorf("temporary files synchronized %d times, want 2", n)
	}
	mf.expectKept("fill", j.ID, own)
}

// TestAdoptionDuringSyncKeepsStore: an account without an owner is adopted
// by the first user between M's lookup and the save. The adoption is no
// move: the account keeps its own store and the save is not refused.
func TestAdoptionDuringSyncKeepsStore(t *testing.T) {
	at := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	mailbox := imapmemserver.NewUser("alice@example.com", "secret")
	imaptest.CreateMailboxes(t, mailbox, "INBOX")
	imaptest.AppendAt(t, mailbox, "INBOX", []byte(groupRaw), at)
	f := newFixture(t, mailbox)
	probe := newInsertProbe(t, f.dbURL)
	a := &store.Account{Name: "cli", Host: f.host, Port: f.port, TLSMode: store.TLSModeNone, Username: "alice@example.com", Enabled: true}
	seal := func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "secret") }
	if err := f.store.CreateAccountSealed(f.ctx, a, seal); err != nil {
		t.Fatal(err)
	}
	own, err := f.store.AccountStoreID(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	mf := &moveFixture{fixture: f}
	syncs := mf.onFirstTempSync(func() error {
		_, err := f.store.CreateUser(f.ctx, "first", "h", true) // adopts the account
		return err
	})
	if r := f.syncer.SyncAccount(f.ctx, a); r.Err != nil || r.New != 1 {
		t.Fatalf("sync: %+v", r)
	}
	if got, err := f.store.GetAccount(f.ctx, a.ID); err != nil || got.OwnerID == nil {
		t.Fatalf("not adopted: %+v %v", got, err)
	}
	if now, err := f.store.AccountStoreID(f.ctx, a.ID); err != nil || now != own {
		t.Errorf("store after the adoption %d (%v), want %d", now, err, own)
	}
	if n := syncs(); n != 1 {
		t.Errorf("temporary files synchronized %d times, want 1", n)
	}
	probe.expect("adopted", true)
}

// TestRedoBound: a save that keeps refusing the batch because the
// account's store changed (store.ErrStoreChanged) is redone
// archive.MaxRedos times, each time with the work of the current store
// (archive.PutFor on the stored file), and then the refusal is returned:
// the run stops and the next one stores the batch.
func TestRedoBound(t *testing.T) {
	f := newFixture(t)
	acc := &store.Account{Kind: store.KindImport, Name: "first"}
	if err := f.store.CreateAccount(f.ctx, acc); err != nil {
		t.Fatal(err)
	}
	lookup := f.store.NewLookup(acc.ID)
	meta, err := archive.PutMeta(f.ctx, f.store, f.blobs, strings.NewReader(groupRaw), acc.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	metas := []store.MessageMeta{meta}
	saves := 0
	err = archive.SaveRedoingForTest(f.ctx, f.blobs, lookup, metas, func() error {
		saves++
		if metas[0].Lookup == nil || metas[0].SHA256 != groupSHA() || metas[0].Subject != "Foerderbescheid" {
			t.Errorf("save %d: meta %+v, want the work of the account's store", saves, metas[0])
		}
		return store.ErrStoreChanged
	})
	if !errors.Is(err, store.ErrStoreChanged) || !strings.Contains(err.Error(), "the batch is stored by the next run") {
		t.Errorf("err %v, want the refusal after the bound", err)
	}
	if saves != 1+archive.MaxRedos {
		t.Errorf("saves %d, want %d", saves, 1+archive.MaxRedos)
	}
	// A refusal once: the redo saves.
	saves = 0
	err = archive.SaveRedoingForTest(f.ctx, f.blobs, lookup, metas, func() error {
		saves++
		if saves == 1 {
			return store.ErrStoreChanged
		}
		return nil
	})
	if err != nil || saves != 2 {
		t.Errorf("one refusal: %d saves, %v", saves, err)
	}
}
