package store_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/contentcrypt"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// The switch of content encryption in the store (#22, part 3a): the
// migration's rollback, the move rule of messages_storage_guard, the rule
// that an attachment text has its row's form, and the legal hold passes
// against rows that change form while a hold matches.

// cryptFixture: otto owns the import account enc on its own store; content
// key 1 is live and open; encryption at rest is recorded on.
type cryptFixture struct {
	st   *store.Store
	url  string
	c    *pgx.Conn
	ctx  context.Context
	keys *contentcrypt.Keys
	otto *store.User
	enc  *store.Account
	sid  int64
}

func newCryptFixture(t *testing.T) *cryptFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	f := &cryptFixture{st: st, url: url, c: connect(t, url), ctx: context.Background(), keys: storetest.ContentKeys(t)}
	var err error
	if f.otto, err = st.CreateUser(f.ctx, "otto", "h", false); err != nil {
		t.Fatal(err)
	}
	f.enc = &store.Account{Kind: store.KindImport, Name: "enc", OwnerID: &f.otto.ID}
	if err := st.CreateAccount(f.ctx, f.enc); err != nil {
		t.Fatal(err)
	}
	f.sid, _ = accountStore(t, f.c, f.enc.ID)
	f.exec(t, `INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, $1)`, make([]byte, 60))
	// Switching on needs encryption at rest on.
	f.exec(t, `INSERT INTO blob_encryption (state, generation, keyring, keyring_id, keyring_generation, current_key)
		VALUES ('on', 1, '\x00', repeat('0', 32), 1, 1)`)
	st.SetContentKeys(f.keys)
	return f
}

func (f *cryptFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.c.Exec(f.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// save writes searchMail(n) into enc's INBOX with its attachment texts.
func (f *cryptFixture) save(t *testing.T, ns ...int) {
	t.Helper()
	fo, err := f.st.GetOrCreateFolder(f.ctx, f.enc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ResetFolder(f.ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	for _, n := range ns {
		m, att := searchMail(n)
		if _, err := f.st.SaveBatch(f.ctx, fo.ID, uint32(n), []store.MessageMeta{m}, //nolint:gosec // small
			[]store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: uint32(n), InternalDate: *m.SentAt}}); err != nil { //nolint:gosec // small
			t.Fatal(err)
		}
		if len(att) == 0 {
			continue
		}
		k := store.MessageKey{Store: f.sid, SHA256: m.SHA256}
		needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		texts := make([]store.AttachmentText, len(att))
		for i, x := range att {
			texts[i] = store.AttachmentText{Part: i + 1, Filename: x.name, Status: x.status, Text: x.text}
		}
		if _, err := f.st.SaveAttachmentTexts(f.ctx, k, texts, needed); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *cryptFixture) switchTo(t *testing.T, on bool) {
	t.Helper()
	if _, err := f.st.SwitchContentEncryption(f.ctx, f.enc.ID, on, nil); err != nil {
		t.Fatal(err)
	}
}

// convert converts enc's rows into the form of its state and ends the
// switch.
func (f *cryptFixture) convert(t *testing.T) {
	t.Helper()
	st, err := f.st.AccountContentState(f.ctx, f.enc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for after := ""; ; {
		b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, st.State, after, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if b.End {
			break
		}
		after = b.Next
	}
	if state, done, err := f.st.FinishContentCrypt(f.ctx, f.enc.ID); err != nil || !done {
		t.Fatalf("finish: %s %v %v", state, done, err)
	}
}

func (f *cryptFixture) held(t *testing.T, id int64) []int {
	t.Helper()
	rows, err := f.c.Query(f.ctx, `SELECT message_sha256::text FROM legal_hold_messages WHERE hold_id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	shas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return numbers(t, shas)
}

func (f *cryptFixture) hold(t *testing.T, q string) int64 {
	t.Helper()
	id, err := f.st.AddLegalHold(f.ctx, store.NewLegalHold{Name: "h", Reason: "r", OwnerID: &f.otto.ID, Filter: &store.HoldFilter{Query: q}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestHoldSealedHitsAfterPlaintextPass (#89, the first gap): a row sealed
// after the sealed pass was set up and before the plaintext matching ran
// is found by its full text in the body, which only the token lookup
// finds: the lookup runs after the plaintext matching. Counter-proof: do
// the lookup in newSealedHoldPass again (prepare called there, and not
// again in run): the hold misses message 1, at "held".
func TestHoldSealedHitsAfterPlaintextPass(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1)        // plaintext
	f.switchTo(t, true) // enabling: the sealed pass walks enc's store
	restore := store.SetHoldPassHook(func(stage string) {
		if stage == "prepared" {
			f.convert(t)
		}
	})
	defer restore()
	// The conversion happens during the matching.
	id := f.hold(t, "vierzehn")
	if _, err := f.st.MatchLegalHold(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_version = 1`); n != 1 {
		t.Fatalf("sealed rows: %d", n)
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Fatalf("held: %v, want [1]", got)
	}
}

// TestHoldRowDecryptedBetweenPasses (#89, the second gap): a row
// decrypted after the plaintext matching (it was sealed then) and before
// the sealed pass (it is plaintext then) is matched by the second
// plaintext matching over accounts whose content encryption changed form
// during the matching. Counter-proof: drop matchChangedForm from
// matchFilterHolds: the hold misses message 1, at "held".
func TestHoldRowDecryptedBetweenPasses(t *testing.T) {
	f := newCryptFixture(t)
	f.switchTo(t, true)
	f.convert(t) // on, nothing to convert yet
	f.save(t, 1) // sealed
	f.switchTo(t, false)
	restore := store.SetHoldPassHook(func(stage string) {
		if stage == "plaintext done" {
			f.convert(t)
		}
	})
	defer restore()
	// The decryption happens during the matching.
	id := f.hold(t, "vierzehn")
	if _, err := f.st.MatchLegalHold(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_version = 0`); n != 1 {
		t.Fatalf("plaintext rows: %d", n)
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Fatalf("held: %v, want [1]", got)
	}
}

func cryptCount(t *testing.T, c *pgx.Conn, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := c.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAttachmentTextFormMatch (#89, the third gap): an attachment text
// never has another form than its row, whatever writes it: a sealed text
// on a plaintext row, a plaintext text on a sealed row and a row sealed
// without its texts all fail at commit; converting the row with its texts
// in one transaction commits. Counter-proof: let the constraint trigger
// attachment_texts_form_match fire only on a filename change: the
// plaintext text on the sealed row commits, at "a plaintext text on a
// sealed row".
func TestAttachmentTextFormMatch(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1, 2)
	f.switchTo(t, true)
	m1, m2 := searchSHA(1), searchSHA(2)
	for what, sql := range map[string]string{
		"a sealed text on a plaintext row": `UPDATE attachment_texts SET crypt_version = 1, crypt_key_id = 1, sealed = '\x01', tokens = '',
			filename = '', body_text = NULL WHERE message_sha256 = '` + m1 + `'`,
		"a row sealed without its texts": `UPDATE messages SET crypt_version = 1, crypt_key_id = 1, sealed_meta = '\x01', tokens = '',
			reference_tags = '{}', message_id = NULL, subject = NULL, from_addr = NULL, body_text = NULL, to_addr = NULL, cc_addr = NULL,
			attachment_names = NULL, in_reply_to = NULL, reference_ids = '{}', thread_id = NULL WHERE sha256 = '` + m2 + `'`,
	} {
		_, err := f.c.Exec(f.ctx, sql)
		if err == nil || !strings.Contains(err.Error(), "is not in the form of its row") {
			t.Errorf("%s: %v", what, err)
		}
	}
	f.convert(t)
	if n := cryptCount(t, f.c, `SELECT count(*) FROM attachment_texts WHERE crypt_version = 1`); n != 2 {
		t.Fatalf("sealed texts: %d", n)
	}
	// A plaintext text on a sealed row, while the account is switched off
	// again and its rows are not yet converted back (the content guard
	// lets plaintext in then).
	f.switchTo(t, false)
	_, err := f.c.Exec(f.ctx, `INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
		VALUES ($1, $2, 9, 'x.pdf', 'ok', 'Text')`, m1, f.sid)
	if err == nil || !strings.Contains(err.Error(), "is not in the form of its row") {
		t.Fatalf("a plaintext text on a sealed row: %v", err)
	}
}

// TestContentCryptMigrationDown: 00054 goes down while no run is open and
// leaves messages_storage_guard as 00047 made it and content_crypt_runs
// gone; it refuses, changing nothing, while a run is open. Counter-proof:
// drop the open-run check from the Down section: the rollback with an
// open run succeeds, at "down with an open run".
func TestContentCryptMigrationDown(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	guard := func() string {
		var def string
		if err := c.QueryRow(ctx, `SELECT pg_get_functiondef('messages_storage_guard'::regproc)`).Scan(&def); err != nil {
			t.Fatal(err)
		}
		return def
	}
	migrateDownTo(t, st, "00054_content_crypt")
	before := guard()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if guard() == before {
		t.Fatal("00054 did not change messages_storage_guard")
	}
	if _, err := c.Exec(ctx, `INSERT INTO content_crypt_runs (account_id, direction) VALUES (1, 'on')`); err != nil {
		t.Fatal(err)
	}
	if m, err := st.MigrateDown(ctx); err == nil || !strings.Contains(err.Error(), "has not ended") {
		t.Fatalf("down with an open run: %s %v", m, err)
	}
	if _, err := c.Exec(ctx, `UPDATE content_crypt_runs SET finished_at = now(), outcome = 'superseded'`); err != nil {
		t.Fatal(err)
	}
	migrateDownTo(t, st, "00054_content_crypt")
	if got := guard(); got != before {
		t.Fatalf("guard after down:\n%s\nwant\n%s", got, before)
	}
	var reg *string
	if err := c.QueryRow(ctx, `SELECT to_regclass('content_crypt_runs')::text`).Scan(&reg); err != nil || reg != nil {
		t.Fatalf("content_crypt_runs after down: %v %v", reg, err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestStorageGuardLegacyMove: a row of store 0 moves into an account's
// store only while that account is being switched on and only it holds
// the row; the move of a row another store holds too, or into an account
// that is off, is refused. Counter-proof: drop the holdings and the
// locations conditions from the guard's move branch: the shared row is
// let past the guard (and refused by a holding trigger with another
// error), at "a row another store holds too".
func TestStorageGuardLegacyMove(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	var accs []*store.Account
	for _, name := range []string{"a", "b"} {
		u, err := st.CreateUser(ctx, name, "h", false)
		if err != nil {
			t.Fatal(err)
		}
		a := &store.Account{Kind: store.KindImport, Name: name, OwnerID: &u.ID}
		if err := st.CreateAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		accs = append(accs, a)
		fo, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		ns := []int{1}
		if name == "a" {
			ns = []int{1, 2}
		}
		for _, n := range ns {
			m, _ := searchMail(n)
			if _, err := st.SaveBatch(ctx, fo.ID, uint32(n), []store.MessageMeta{m}, //nolint:gosec // small
				[]store.Location{{FolderID: fo.ID, UID: uint32(n), InternalDate: *m.SentAt}}); err != nil { //nolint:gosec // small
				t.Fatal(err)
			}
		}
	}
	storetest.Upgraded(t, url)
	aStore, _ := accountStore(t, c, accs[0].ID)
	move := func(n int) error {
		_, err := c.Exec(ctx, `UPDATE messages SET store_id = $1 WHERE store_id = 0 AND sha256 = $2`, aStore, searchSHA(n))
		return err
	}
	if err := move(2); err == nil || !strings.Contains(err.Error(), "cannot move") {
		t.Fatalf("into an account that is off: %v", err)
	}
	storetest.SetContentState(t, url, accs[0].ID, store.ContentEnabling)
	if err := move(1); err == nil || !strings.Contains(err.Error(), "cannot move") {
		t.Fatalf("a row another store holds too: %v", err)
	}
	if err := move(2); err != nil {
		t.Fatalf("a row only the enabling account holds: %v", err)
	}
	if n := cryptCount(t, c, `SELECT count(*) FROM message_locations WHERE store_id = $1`, aStore); n != 1 {
		t.Fatalf("locations on the moved row: %d", n)
	}
	if n := cryptCount(t, c, `SELECT count(*) FROM store_holdings WHERE store_id = $1`, aStore); n != 1 {
		t.Fatalf("holdings left: %d, want the one of message 1", n)
	}
}

// TestDecryptingRefusesSwitchedOnAccount (#22, part 3a, review 2 finding
// 1): `encryption disable` checks for content encryption in use
// (RetireContentKeysUnused) before it moves encryption at rest to
// decrypting. A switch on that commits between the two is seen by the
// move, which refuses and leaves encryption at rest on; a switch on after
// the move is refused. Counter-proof: drop the check from
// SetBlobEncryption: the move to decrypting succeeds with the account
// enabling.
func TestDecryptingRefusesSwitchedOnAccount(t *testing.T) {
	f := newCryptFixture(t)
	if n, err := f.st.RetireContentKeysUnused(f.ctx); err != nil || n != 1 {
		t.Fatalf("retire: %d %v", n, err)
	}
	// The switch on creates a new content key (key 1 is retired).
	wrap := func(uint16) (uint32, []byte, error) { return 1, make([]byte, 60), nil }
	sw, err := f.st.SwitchContentEncryption(f.ctx, f.enc.ID, true, wrap)
	if err != nil || !sw.KeyCreated {
		t.Fatalf("switch on after the check: %+v %v", sw, err)
	}
	err = f.st.SetBlobEncryption(f.ctx, store.BlobDecrypting, store.KeyringCopy{})
	var inUse *store.ContentInUseError
	if !errors.As(err, &inUse) || len(inUse.Accounts) != 1 || inUse.Accounts[0].ID != f.enc.ID {
		t.Fatalf("decrypting with an account switched on: %v", err)
	}
	if be, err := f.st.BlobEncryption(f.ctx); err != nil || be.State != store.BlobOn {
		t.Fatalf("encryption at rest after the refusal: %+v %v", be, err)
	}
	// Off again, converted: the move goes ahead, and a switch on now is
	// refused.
	f.switchTo(t, false)
	f.convert(t)
	if err := f.st.SetBlobEncryption(f.ctx, store.BlobDecrypting, store.KeyringCopy{}); err != nil {
		t.Fatalf("decrypting with every account off: %v", err)
	}
	_, err = f.st.SwitchContentEncryption(f.ctx, f.enc.ID, true, wrap)
	var notOn *store.AtRestNotOnError
	if !errors.As(err, &notOn) || notOn.State != store.BlobDecrypting {
		t.Fatalf("switch on while decrypting: %v", err)
	}
}
