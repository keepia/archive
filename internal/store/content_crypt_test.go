package store_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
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
	f.saveTo(t, f.enc, f.sid, ns...)
}

// saveTo writes searchMail(n) into the INBOX of acc, on the store sid,
// with its attachment texts.
func (f *cryptFixture) saveTo(t *testing.T, acc *store.Account, sid int64, ns ...int) {
	t.Helper()
	fo, err := f.st.GetOrCreateFolder(f.ctx, acc.ID, "INBOX")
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
		k := store.MessageKey{Store: sid, SHA256: m.SHA256}
		needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		texts := make([]store.AttachmentText, len(att))
		for i, x := range att {
			texts[i] = store.AttachmentText{Part: i + 1, Filename: x.name, Status: x.status, Text: x.text}
		}
		if _, err := f.st.SaveAttachmentTexts(f.ctx, k, texts, needed, 0); err != nil {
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

// convertErr is convert for a goroutine: it returns what fails.
func (f *cryptFixture) convertErr() error {
	st, err := f.st.AccountContentState(f.ctx, f.enc.ID)
	if err != nil {
		return err
	}
	for after := ""; ; {
		b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, st.State, after, 0, 0)
		if err != nil {
			return err
		}
		if b.End {
			break
		}
		after = b.Next
	}
	if state, done, err := f.st.FinishContentCrypt(f.ctx, f.enc.ID); err != nil || !done {
		return fmt.Errorf("finish: %s %v %w", state, done, err)
	}
	return nil
}

// switchErr is switchTo for a goroutine.
func (f *cryptFixture) switchErr(on bool) error {
	_, err := f.st.SwitchContentEncryption(f.ctx, f.enc.ID, on, nil)
	return err
}

// waitLockOrSignal returns once a statement of the test's database waits
// for a lock (true) or sig delivers (false).
func waitLockOrSignal(t *testing.T, conn *pgx.Conn, sig <-chan struct{}) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(t))
	defer cancel()
	for {
		select {
		case <-sig:
			return false
		default:
		}
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatalf("waiting for a lock wait or a signal: %v", err)
		}
		if n > 0 {
			return true
		}
	}
}

// TestHoldSealedHitsAfterPlaintextPass (#89, the first gap; #110): a
// conversion that starts while a hold matches waits for the matching (the
// content form lock), so the row is still plaintext for the plaintext
// matching and held; the conversion then seals it. Counter-proof: drop
// the holdContentForm call from matchFilterHolds: the conversion runs
// during the matching and the test fails at "the conversion did not
// wait".
func TestHoldSealedHitsAfterPlaintextPass(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1)        // plaintext
	f.switchTo(t, true) // enabling: the sealed pass walks enc's store
	done := make(chan struct{})
	var convErr error
	waited := false
	restore := store.SetHoldPassHook(func(stage string) {
		if stage != "prepared" {
			return
		}
		go func() {
			defer close(done)
			convErr = f.convertErr()
		}()
		waited = waitLockOrSignal(t, f.c, done)
	})
	defer restore()
	id := f.hold(t, "vierzehn")
	if _, err := f.st.MatchLegalHold(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	<-done
	if convErr != nil {
		t.Fatal(convErr)
	}
	if !waited {
		t.Fatal("the conversion did not wait for the matching")
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_version = 1`); n != 1 {
		t.Fatalf("sealed rows: %d", n)
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Fatalf("held: %v, want [1]", got)
	}
}

// TestHoldRowDecryptedBetweenPasses (#89, the second gap; #110): a
// decryption that starts after the plaintext matching waits for the
// matching, so the sealed pass sees the row sealed and holds it.
// Counter-proof: drop the holdContentForm call from matchFilterHolds: the
// test fails at "the conversion did not wait" (matchChangedForm still
// holds the row then).
func TestHoldRowDecryptedBetweenPasses(t *testing.T) {
	f := newCryptFixture(t)
	f.switchTo(t, true)
	f.convert(t) // on, nothing to convert yet
	f.save(t, 1) // sealed
	f.switchTo(t, false)
	done := make(chan struct{})
	var convErr error
	waited := false
	restore := store.SetHoldPassHook(func(stage string) {
		if stage != "plaintext done" {
			return
		}
		go func() {
			defer close(done)
			convErr = f.convertErr()
		}()
		waited = waitLockOrSignal(t, f.c, done)
	})
	defer restore()
	id := f.hold(t, "vierzehn")
	if _, err := f.st.MatchLegalHold(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	<-done
	if convErr != nil {
		t.Fatal(convErr)
	}
	if !waited {
		t.Fatal("the conversion did not wait for the matching")
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_version = 0`); n != 1 {
		t.Fatalf("plaintext rows: %d", n)
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Fatalf("held: %v, want [1]", got)
	}
}

// TestHoldRowSwitchedTwiceDuringMatching (#110; the second review of #113,
// finding 7b): the owner switches the account off and on again while a
// hold matches. Without the content form lock the row would be sealed for
// the plaintext matching, plaintext for the sealed pass and sealed again
// for the second plaintext matching, and no pass would hold it. The
// conversions wait for the matching, so the row keeps its form and is
// held. Counter-proof: drop the holdContentForm call from
// matchFilterHolds: the hold misses message 1, at "held".
func TestHoldRowSwitchedTwiceDuringMatching(t *testing.T) {
	f := newCryptFixture(t)
	f.switchTo(t, true)
	f.convert(t)
	f.save(t, 1) // sealed
	decrypted, proceed, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var convErr error
	restore := store.SetHoldPassHook(func(stage string) {
		switch stage {
		case "plaintext done":
			go func() {
				defer close(done)
				convErr = func() error {
					if err := f.switchErr(false); err != nil {
						return err
					}
					if err := f.convertErr(); err != nil {
						return err
					}
					close(decrypted)
					<-proceed
					if err := f.switchErr(true); err != nil {
						return err
					}
					return f.convertErr()
				}()
			}()
			waitLockOrSignal(t, f.c, decrypted)
		case "sealed done":
			close(proceed)
			waitLockOrSignal(t, f.c, done)
		}
	})
	defer restore()
	id := f.hold(t, "vierzehn")
	if _, err := f.st.MatchLegalHold(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	<-done
	if convErr != nil {
		t.Fatal(convErr)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_version = 1`); n != 1 {
		t.Fatalf("sealed rows: %d", n)
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Fatalf("held: %v, want [1]", got)
	}
}

// TestHoldSealedDuringMatchingWithoutFormLock (#89, the first gap; kept
// for the second defence by #110): with the content form lock bypassed, a
// row sealed after the sealed pass was set up and before the plaintext
// matching ran is found by its full text in the body, which only the
// token lookup finds: the lookup runs after the plaintext matching.
// Counter-proof: do the lookup in newSealedHoldPass again (prepare called
// there, and not again in run): the hold misses message 1, at "held".
func TestHoldSealedDuringMatchingWithoutFormLock(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1)        // plaintext
	f.switchTo(t, true) // enabling: the sealed pass walks enc's store
	defer store.BypassContentForm()()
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

// TestHoldDecryptedDuringMatchingWithoutFormLock (#89, the second gap;
// kept for the second defence by #110): with the content form lock
// bypassed, a row decrypted after the plaintext matching (it was sealed
// then) and before the sealed pass (it is plaintext then) is matched by
// the second plaintext matching over accounts whose content encryption
// changed form during the matching. Counter-proof: drop matchChangedForm
// from matchFilterHolds: the hold misses message 1, at "held".
func TestHoldDecryptedDuringMatchingWithoutFormLock(t *testing.T) {
	f := newCryptFixture(t)
	f.switchTo(t, true)
	f.convert(t) // on, nothing to convert yet
	f.save(t, 1) // sealed
	f.switchTo(t, false)
	defer store.BypassContentForm()()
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

// TestHoldMatchingWithWaitingConversionsOnSmallPool (#110; both reviews
// of PR #115, finding 1): on a pool of two connections, two conversion
// batches wait for the content form lock while a hold matches. The
// matching holds the lock on a connection outside the pool, and only one
// batch waits in PostgreSQL with a pool connection (formWaitSlot); the
// other waits without one. So the matching finds a connection for each of
// its queries and ends, and the batches convert after it. Counter-proofs:
// give waitContentForm no wait slot (both batches keep a connection), or
// take the matching's lock on a pool connection (the lock and one batch
// keep one each): the matching waits for the pool, the batches wait for
// the matching, and the test fails at "the matching" when its context
// ends.
func TestHoldMatchingWithWaitingConversionsOnSmallPool(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1)        // plaintext
	f.switchTo(t, true) // enabling
	ctx, cancel := context.WithTimeout(f.ctx, testwait.Limit(t))
	defer cancel()
	small, err := store.Open(ctx, storetest.WithMaxConns(t, f.url, 2))
	if err != nil {
		t.Fatal(err)
	}
	// Close waits for every connection: the batches end first.
	var wg sync.WaitGroup
	defer small.Close()
	defer wg.Wait()
	defer cancel()
	small.SetContentKeys(f.keys)
	errs := make([]error, 2)
	restore := store.SetHoldPassHook(func(stage string) {
		if stage != "prepared" {
			return
		}
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = small.ConvertContent(ctx, f.enc.ID, f.sid, store.ContentEnabling, "", 0, 0)
			}()
		}
		// Both batches wait: in PostgreSQL, or for the wait slot.
		for formWaitingInPostgres(t, f.c)+small.ContentFormWaiters() != 2 {
			if ctx.Err() != nil {
				t.Fatalf("waiting for two waiting batches: %v", ctx.Err())
			}
		}
	})
	defer restore()
	id := f.hold(t, "vierzehn")
	if _, err := small.MatchLegalHold(ctx, id); err != nil {
		t.Fatalf("the matching: %v", err)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("batch %d: %v", i, err)
		}
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_version = 1`); n != 1 {
		t.Fatalf("sealed rows: %d", n)
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Fatalf("held: %v, want [1]", got)
	}
}

// formWaitingInPostgres counts the sessions of the test's database that
// wait for the content form lock.
func formWaitingInPostgres(t *testing.T, c *pgx.Conn) int {
	t.Helper()
	var n int
	if err := c.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND classid = $1 AND objid = 0 AND NOT granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, 0x6d6a).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cryptCount(t *testing.T, c *pgx.Conn, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := c.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestFinishWaitsForSealedTextWhileDisabling (#22, part 3a plan test,
// added by #110): while an account is disabling, a sealed attachment text
// keeps the switch from ending even when every row is plaintext. The
// form check of attachment texts makes that state unreachable for
// writers, so the test writes it with the triggers off
// (session_replication_role = replica); the end condition is the second
// defence. Counter-proof: drop ContentWrongTexts from storeWrong: the
// switch ends off with the sealed text, at "finish with a sealed text".
func TestFinishWaitsForSealedTextWhileDisabling(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1) // with an attachment text
	f.switchTo(t, true)
	f.convert(t)
	f.switchTo(t, false)
	for after := ""; ; {
		b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, store.ContentDisabling, after, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if b.End {
			break
		}
		after = b.Next
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM attachment_texts WHERE store_id = $1 AND crypt_version = 0 AND status = 'ok'`, f.sid); n != 1 {
		t.Fatalf("plaintext attachment texts: %d", n)
	}
	f.exec(t, `SET session_replication_role = replica`)
	f.exec(t, `UPDATE attachment_texts SET crypt_version = 1, crypt_key_id = 1, sealed = '\x01', tokens = '', filename = '', body_text = NULL
		WHERE store_id = $1 AND status = 'ok'`, f.sid)
	f.exec(t, `SET session_replication_role = DEFAULT`)
	if state, done, err := f.st.FinishContentCrypt(f.ctx, f.enc.ID); err != nil || done || state != store.ContentDisabling {
		t.Fatalf("finish with a sealed text: %s %v %v", state, done, err)
	}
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
	migrateDownTo(t, st, "00055_content_encryption_rights", "00054_content_crypt")
	before := guard()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if guard() == before {
		t.Fatal("00054 did not change messages_storage_guard")
	}
	migrateDownTo(t, st, "00055_content_encryption_rights")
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

// walk runs ConvertContent over enc's store from the start to the end,
// rows at a time, in the form of state.
func (f *cryptFixture) walk(t *testing.T, state string, rows int) {
	t.Helper()
	for after := ""; ; {
		b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, state, after, rows, 0)
		if err != nil {
			t.Fatal(err)
		}
		if b.End || b.Changed {
			return
		}
		after = b.Next
	}
}

// TestFinishContentCryptEndCondition (#22, part 3a; review 2 finding 2):
// the run ends only when no message row, attachment text or envelope of
// the account's store is in the wrong form. In each case one value is
// left in the wrong form before FinishContentCrypt: it does not end the
// run and leaves the state; a second walk converts the value, and then
// the run ends. Messages 1 (with an attachment text) and 3 (without) are
// saved; the value left wrong is the only wrong one, so each case depends
// on one table's check. Counter-proofs, each in storeWrong: drop the
// messages check: "enabling, a plaintext row" and "disabling, a sealed
// row" fail; drop the attachment texts check: "enabling, a text under
// the old key" fails; drop the envelopes check: "enabling, a plaintext
// envelope" and "disabling, a sealed envelope" fail.
func TestFinishContentCryptEndCondition(t *testing.T) {
	type sealedEnvelope struct {
		key      int16
		sealed   []byte
		tokens   string
		addrKeys []string
	}
	location := func(t *testing.T, f *cryptFixture, n int) int64 {
		t.Helper()
		m, _ := searchMail(n)
		var loc int64
		if err := f.c.QueryRow(f.ctx, `SELECT id FROM message_locations WHERE store_id = $1 AND message_sha256 = $2`, f.sid, m.SHA256).Scan(&loc); err != nil {
			t.Fatal(err)
		}
		return loc
	}
	plainEnvelope := func(t *testing.T, f *cryptFixture, loc int64) {
		t.Helper()
		f.exec(t, `INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, helo, addr_keys)
			VALUES ($1, 'x@example.com', '{erika@example.com}', 'erika@example.com', 'mx.example.com', '{erika@example.com,x@example.com}')`, loc)
	}
	for _, c := range []struct {
		name  string
		state string // the state left with one value in the wrong form
		// prepare saves, switches and converts, and leaves one value in
		// the wrong form; the end walks with rows at a time.
		prepare func(t *testing.T, f *cryptFixture)
	}{
		{"enabling, a plaintext row", store.ContentEnabling, func(t *testing.T, f *cryptFixture) {
			f.save(t, 1, 3)
			f.switchTo(t, true)
			// One batch of one row: message 1 is sealed, 3 is left.
			if b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, store.ContentEnabling, "", 1, 0); err != nil || b.Converted != 1 {
				t.Fatalf("first batch: %+v %v", b, err)
			}
		}},
		{"enabling, a text under the old key", store.ContentEnabling, func(t *testing.T, f *cryptFixture) {
			f.save(t, 1, 3)
			f.switchTo(t, true)
			f.walk(t, store.ContentEnabling, 0)
			// Key 2 becomes current; the rows (by SQL) are under it, the
			// attachment text of message 1 stays under key 1.
			k2 := make([]byte, contentcrypt.KeySize)
			if _, err := rand.Read(k2); err != nil {
				t.Fatal(err)
			}
			if err := f.keys.Add(2, k2); err != nil {
				t.Fatal(err)
			}
			f.exec(t, `INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (2, 1, $1)`, make([]byte, 60))
			f.exec(t, `UPDATE messages SET crypt_key_id = 2 WHERE store_id = $1`, f.sid)
		}},
		{"enabling, a plaintext envelope", store.ContentEnabling, func(t *testing.T, f *cryptFixture) {
			f.save(t, 1, 3)
			f.switchTo(t, true)
			f.walk(t, store.ContentEnabling, 0)
			// An envelope that arrives in plaintext while enabling.
			plainEnvelope(t, f, location(t, f, 3))
		}},
		{"disabling, a sealed row", store.ContentDisabling, func(t *testing.T, f *cryptFixture) {
			f.save(t, 1, 3)
			f.switchTo(t, true)
			f.convert(t)
			f.switchTo(t, false)
			if b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, store.ContentDisabling, "", 1, 0); err != nil || b.Converted != 1 {
				t.Fatalf("first batch: %+v %v", b, err)
			}
		}},
		{"disabling, a sealed envelope", store.ContentDisabling, func(t *testing.T, f *cryptFixture) {
			f.save(t, 1, 3)
			loc := location(t, f, 3)
			plainEnvelope(t, f, loc)
			f.switchTo(t, true)
			f.convert(t)
			var e sealedEnvelope
			if err := f.c.QueryRow(f.ctx, `SELECT crypt_key_id, sealed, rcpt_tokens::text, addr_keys FROM envelopes WHERE location_id = $1 AND crypt_version = 1`, loc).
				Scan(&e.key, &e.sealed, &e.tokens, &e.addrKeys); err != nil {
				t.Fatal(err)
			}
			f.switchTo(t, false)
			f.walk(t, store.ContentDisabling, 0)
			// The envelope sealed again, as before the switch off.
			f.exec(t, `UPDATE envelopes SET crypt_version = 1, crypt_key_id = $2, sealed = $3, rcpt_tokens = $4::tsvector,
				mail_from = NULL, rcpt_to = NULL, rcpt_text = NULL, helo = '', addr_keys = $5 WHERE location_id = $1`, loc, e.key, e.sealed, e.tokens, e.addrKeys)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCryptFixture(t)
			c.prepare(t, f)
			state, done, err := f.st.FinishContentCrypt(f.ctx, f.enc.ID)
			if err != nil || done || state != c.state {
				t.Fatalf("finish with a value in the wrong form: %s %v %v, want %s, not done", state, done, err, c.state)
			}
			if st, err := f.st.AccountContentState(f.ctx, f.enc.ID); err != nil || st.State != c.state {
				t.Fatalf("state after finish: %s %v", st.State, err)
			}
			f.walk(t, c.state, 0)
			want := store.ContentOn
			if c.state == store.ContentDisabling {
				want = store.ContentOff
			}
			if state, done, err := f.st.FinishContentCrypt(f.ctx, f.enc.ID); err != nil || !done || state != want {
				t.Fatalf("finish after the second walk: %s %v %v, want %s", state, done, err, want)
			}
		})
	}
}

// TestSettleRowEncryptOnlyWhileEnabling (review 2 finding 8): a move of
// a legacy row for the job content_crypt (SettleMode.Encrypt) reads the
// account's state under its lock: an account switched off since the job
// read it gets no move and no error, the row stays in store 0; enabling,
// the row moves. Counter-proof: drop the storeEnabling check from
// SettleRow: the guard refuses the move ("cannot move") and the test
// fails at "switched off".
func TestSettleRowEncryptOnlyWhileEnabling(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	u, err := st.CreateUser(ctx, "a", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	a := &store.Account{Kind: store.KindImport, Name: "a", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	fo, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	m, _ := searchMail(2)
	if _, err := st.SaveBatch(ctx, fo.ID, 2, []store.MessageMeta{m}, []store.Location{{FolderID: fo.ID, UID: 2, InternalDate: *m.SentAt}}); err != nil {
		t.Fatal(err)
	}
	storetest.Upgraded(t, url)
	// No message job holds the row back (SplitRowDeferred).
	if _, err := c.Exec(ctx, `DELETE FROM jobs WHERE message_sha256 = $1`, m.SHA256); err != nil {
		t.Fatal(err)
	}
	aStore, _ := accountStore(t, c, a.ID)
	k := store.MessageKey{Store: 0, SHA256: m.SHA256}
	settle := func() (store.SettleResult, error) {
		return st.SettleRow(ctx, k, store.SettleMode{Encrypt: aStore}, map[int64]string{aStore: "moved/" + m.SHA256},
			func(int64) bool { return true }, 0)
	}
	if res, err := settle(); err != nil || res.Moved != 0 || res.Deferred || res.Gone {
		t.Fatalf("switched off: %+v %v, want no move", res, err)
	}
	if n := cryptCount(t, c, `SELECT count(*) FROM messages WHERE store_id = 0 AND sha256 = $1`, m.SHA256); n != 1 {
		t.Fatalf("the row left store 0 while off")
	}
	storetest.SetContentState(t, url, a.ID, store.ContentEnabling)
	if res, err := settle(); err != nil || res.Moved != aStore {
		t.Fatalf("enabling: %+v %v, want a move into %d", res, err, aStore)
	}
}

// TestSwitchSeesStoreSwitchedMeanwhile (review 1 finding 5): a switch on
// waits for the account lock while a store switch of the account (a
// separation from its deduplicating group's store) commits; it then sees
// the account's new own store, needs no separation of its own, and
// switches. Counter-proof: join message_stores in LockAccountContent
// again (the FOR UPDATE OF a statement): the switch reads the old store
// row against the new store_id and fails with "not found".
func TestSwitchSeesStoreSwitchedMeanwhile(t *testing.T) {
	f := newCryptFixture(t)
	dedup, err := f.st.CreateGroupWith(f.ctx, "Dedup", true)
	if err != nil {
		t.Fatal(err)
	}
	gina, err := f.st.CreateUserInGroup(f.ctx, store.NewUser{Name: "gina", PasswordHash: "h", GroupID: dedup.ID})
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Kind: store.KindImport, Name: "g", OwnerID: &gina.ID}
	if err := f.st.CreateAccount(f.ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, own := accountStore(t, f.c, acc.ID); own {
		t.Fatal("g is not on its group's store")
	}
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var own int64
	if err := tx.QueryRow(f.ctx, `SELECT store_switch($1)`, acc.ID).Scan(&own); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var sw store.ContentSwitch
	go func() {
		var err error
		sw, err = f.st.SwitchContentEncryption(f.ctx, acc.ID, true, nil)
		done <- err
	}()
	waitForLockWait(t, connect(t, f.url), done)
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || sw.To != store.ContentEnabling || sw.Separation != nil {
		t.Fatalf("switch on after the store switch: %+v %v", sw, err)
	}
	if s, ok := accountStore(t, f.c, acc.ID); s != own || !ok {
		t.Fatalf("store %d own %v, want %d", s, ok, own)
	}
}

// TestConvertContentWaitsForBlobLock (review 2 finding 6): a conversion
// batch takes the blob lock shared, so it waits while a deletion or purge
// batch holds it exclusively (and locks the locations in its own order)
// instead of deadlocking with it on the locations. Counter-proof: run
// ConvertContent without the blob lock (inWriteTx(ctx, false, ...)): the
// batch ends without waiting, and the test fails at "a statement waiting
// for a lock".
func TestConvertContentWaitsForBlobLock(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1, 3)
	f.switchTo(t, true)
	obs := connect(t, f.url)
	if _, err := obs.Exec(f.ctx, `SELECT pg_advisory_lock($1, 0)`, 0x6d62); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var b store.ContentBatch
	go func() {
		var err error
		b, err = f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, store.ContentEnabling, "", 0, 0)
		done <- err
	}()
	waitForLockWait(t, connect(t, f.url), done)
	if _, err := obs.Exec(f.ctx, `SELECT pg_advisory_unlock($1, 0)`, 0x6d62); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || b.Converted != 2 {
		t.Fatalf("the batch after the blob lock: %+v %v", b, err)
	}
}

// TestAccountGoneEndsContentRun (review 2 finding 10): an account whose
// switch is open (its job may have failed) is deleted, or purged: its
// open run ends with it, and the migration's rollback is not blocked by
// it. Counter-proofs: drop EndContentCryptRun from deleteOrRemoveAccount:
// "deleted without mail" fails at "open runs"; from FinishPurge:
// "purged" fails there.
func TestAccountGoneEndsContentRun(t *testing.T) {
	for _, c := range []struct {
		name string
		gone func(t *testing.T, f *cryptFixture)
	}{
		{"deleted without mail", func(t *testing.T, f *cryptFixture) {
			a, err := f.st.GetAccount(f.ctx, f.enc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if res, err := f.st.DeleteOrRemoveAccount(f.ctx, a.Ref()); err != nil || res != store.AccountDeleted {
				t.Fatalf("delete: %v %v", res, err)
			}
		}},
		{"purged", func(t *testing.T, f *cryptFixture) {
			f.save(t, 1)
			a, err := f.st.GetAccount(f.ctx, f.enc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := f.st.RemoveAccountLocked(f.ctx, a.Ref()); err != nil || !ok {
				t.Fatalf("remove: %v %v", ok, err)
			}
			preview, err := f.st.PurgePreview(f.ctx, f.enc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if a, err = f.st.GetAccount(f.ctx, f.enc.ID); err != nil {
				t.Fatal(err)
			}
			p, err := f.st.ConfirmPurge(f.ctx, a.Ref(), preview.Deleted, nil)
			if err != nil {
				t.Fatal(err)
			}
			for {
				res, err := f.st.PurgeBatch(f.ctx, p.ID, 100, 0)
				if err != nil {
					t.Fatal(err)
				}
				if res.Done {
					break
				}
			}
			if _, err := f.st.FinishPurge(f.ctx, p.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCryptFixture(t)
			f.switchTo(t, true)
			c.gone(t, f)
			if n := cryptCount(t, f.c, `SELECT count(*) FROM content_crypt_runs WHERE finished_at IS NULL`); n != 0 {
				t.Fatalf("open runs after the account is gone: %d", n)
			}
		})
	}
}

// TestHoldMatchingFailsWhenFormLockLost (#116): the session that holds
// the content form lock for a matching ends after the passes; the
// matching fails with ErrContentFormLost and does not record the hold as
// matched (so it keeps covering its whole scope), and the match it stored
// stays. Counter-proof: drop the hold.end check from matchFilterHolds:
// the test fails at "matching after the lock connection died: err <nil>".
func TestHoldMatchingFailsWhenFormLockLost(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1) // plaintext, matches
	var terminated int64
	var hookErr error
	restore := store.SetHoldPassHook(func(stage string) {
		if stage != "sealed done" {
			return
		}
		// The timeout form of pg_terminate_backend returns once the
		// backend is gone.
		hookErr = f.c.QueryRow(f.ctx, `SELECT count(*) FILTER (WHERE pg_terminate_backend(l.pid, $1))
			FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
			WHERE a.datname = current_database() AND l.locktype = 'advisory'
			  AND l.classid = 28010 AND l.objid = 0 AND l.granted`, testwait.Limit(t).Milliseconds()).Scan(&terminated)
	})
	defer restore()
	id := f.hold(t, "vierzehn")
	_, err := f.st.MatchLegalHold(f.ctx, id)
	if hookErr != nil || terminated != 1 {
		t.Fatalf("terminating the lock connection: %d terminated, %v", terminated, hookErr)
	}
	if !errors.Is(err, store.ErrContentFormLost) {
		t.Fatalf("matching after the lock connection died: err %v", err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM legal_holds WHERE id = $1 AND matched_at IS NULL`, id); n != 1 {
		t.Errorf("the hold was recorded as matched")
	}
	if got := f.held(t, id); !slices.Equal(got, []int{1}) {
		t.Errorf("held: %v, want [1]", got)
	}
}

// TestContentFormEndSeesMissingLock (#116): ending a hold whose lock is
// gone while its session lives gives ErrContentFormLost; with a cancelled
// context it gives the cancellation, not ErrContentFormLost.
// Counter-proof: ignore the boolean in end: the test fails at "end after
// an unlock: <nil>".
func TestContentFormEndSeesMissingLock(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	if err := st.ContentFormEndAfterUnlock(ctx); !errors.Is(err, store.ErrContentFormLost) {
		t.Errorf("end after an unlock: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.ContentFormEndAfterUnlock(cancelled); !errors.Is(err, context.Canceled) || errors.Is(err, store.ErrContentFormLost) {
		t.Errorf("end with a cancelled context: %v, want the cancellation", err)
	}
}
