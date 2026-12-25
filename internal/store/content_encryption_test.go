package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Content encryption, part 1a (#22, pklnx/archivum#69): the schema of
// migration 00053, its triggers, account_store_for and the content keys.
// Tests set the account state directly, as nothing switches an account on
// before part 3.

// contentSHA is the hash of test message n.
func contentSHA(n int) string { return fmt.Sprintf("c0%062x", n) }

// contentFixture: otto's account "o" in group Aus (no deduplication) with
// its own store own, and gina's account "g" in group Dedup on the group's
// store grp. In own: a sealed row (sealed, with a sealed attachment text,
// location sealedLoc with a sealed envelope, and location spareLoc without
// an envelope) and a plaintext row. In grp: a plaintext row with location
// grpLoc.
type contentFixture struct {
	st         *store.Store
	c          *pgx.Conn
	url        string
	ottoID     int64
	o, g       int64 // account ids
	own, grp   int64 // store ids
	oFolder    int64
	gFolder    int64
	sealedLoc  int64
	spareLoc   int64
	grpLoc     int64
	ginaID     int64
	dedupGroup int64
}

const (
	shaSealed = 1
	shaPlain  = 2
	shaGroup  = 3
)

func newContentFixture(t *testing.T) *contentFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	f := &contentFixture{st: st, c: connect(t, url), url: url}
	dedup, err := st.CreateGroupWith(ctx, "Dedup", true)
	if err != nil {
		t.Fatal(err)
	}
	f.dedupGroup = dedup.ID
	aus, err := st.CreateGroupWith(ctx, "Aus", false)
	if err != nil {
		t.Fatal(err)
	}
	gina, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "gina", PasswordHash: "h", GroupID: dedup.ID})
	if err != nil {
		t.Fatal(err)
	}
	otto, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "otto", PasswordHash: "h", GroupID: aus.ID})
	if err != nil {
		t.Fatal(err)
	}
	f.ginaID, f.ottoID = gina.ID, otto.ID
	for _, a := range []struct {
		owner          int64
		name           string
		id, sid, folde *int64
	}{{gina.ID, "g", &f.g, &f.grp, &f.gFolder}, {otto.ID, "o", &f.o, &f.own, &f.oFolder}} {
		acc := &store.Account{Kind: store.KindImport, Name: a.name, OwnerID: &a.owner}
		if err := st.CreateAccount(ctx, acc); err != nil {
			t.Fatal(err)
		}
		*a.id = acc.ID
		sid, err := st.AccountStoreID(ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		*a.sid = sid
		fo, err := st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		*a.folde = fo.ID
	}
	if _, own := accountStore(t, f.c, f.g); own {
		t.Fatal("g is not on its group's store")
	}
	f.exec(t, sealedRowSQL, contentSHA(shaSealed), f.own)
	f.exec(t, plainRowSQL, contentSHA(shaPlain), f.own)
	f.exec(t, plainRowSQL, contentSHA(shaGroup), f.grp)
	f.exec(t, sealedTextSQL, contentSHA(shaSealed), f.own)
	f.sealedLoc = f.location(t, f.oFolder, f.own, shaSealed, 1)
	f.spareLoc = f.location(t, f.oFolder, f.own, shaSealed, 2)
	f.grpLoc = f.location(t, f.gFolder, f.grp, shaGroup, 1)
	f.exec(t, sealedEnvelopeSQL, f.sealedLoc)
	return f
}

// The rows of each form, as the write paths of part 1b will write them.
const (
	plainRowSQL = `INSERT INTO messages (sha256, size, stored_path, store_id, subject, from_addr, body_text)
		VALUES ($1, 10, 'p', $2, 'Betreff zäqmarker', 'a@example.com', 'Text')`
	sealedRowSQL = `INSERT INTO messages (sha256, size, stored_path, store_id, crypt_version, crypt_key_id, sealed_meta, sealed_body, tokens, reference_tags)
		VALUES ($1, 10, 's', $2, 1, 1, '\x01', '\x02', 'tok', '{}')`
	plainTextSQL = `INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
		VALUES ($1, $2, 0, 'a.pdf', 'ok', 'Anhang')`
	sealedTextSQL = `INSERT INTO attachment_texts (message_sha256, store_id, part_index, status, crypt_version, crypt_key_id, sealed, tokens)
		VALUES ($1, $2, 1, 'ok', 1, 1, '\x03', 'tok')`
	plainEnvelopeSQL = `INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, helo, addr_keys)
		VALUES ($1, 'a@example.com', '{b@example.com}', 'b@example.com', 'mx', '{a@example.com,b@example.com}')`
	sealedEnvelopeSQL = `INSERT INTO envelopes (location_id, crypt_version, crypt_key_id, sealed, rcpt_tokens, addr_keys)
		VALUES ($1, 1, 1, '\x04', 'tok', '{}')`
)

func (f *contentFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.c.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (f *contentFixture) location(t *testing.T, folder, sid int64, sha, uid int) int64 {
	t.Helper()
	var id int64
	if err := f.c.QueryRow(context.Background(), `INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, store_id)
		VALUES ($1, $2, 1, $3, $4) RETURNING id`, contentSHA(sha), folder, uid, sid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *contentFixture) setState(t *testing.T, account int64, state string) {
	t.Helper()
	f.exec(t, `UPDATE accounts SET content_encryption = $2 WHERE id = $1`, account, state)
}

// try runs sql in a transaction that is rolled back, and returns its error.
func (f *contentFixture) try(t *testing.T, sql string, args ...any) error {
	t.Helper()
	ctx := context.Background()
	tx, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

// refused checks that err is the trigger's check violation with want in
// its message.
func refused(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || sqlStateOf(err) != "23514" || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: want a refusal with %q, got %v", what, want, err)
	}
}

// TestContentPlaintextRefused: with the account's content encryption on,
// plaintext content is refused in each of the three tables of its store:
// a new message row, a sealed row turned back into plaintext, an
// attachment text and an envelope. The same writes into a group store, and
// into the store of an account that is enabling, are allowed.
// Counter-proofs: drop the trigger of one table from migration 00053
// (messages_content_guard, attachment_texts_content_guard or
// envelopes_content_guard), and that table's case commits: the test fails
// at "messages", "attachment_texts" or "envelopes".
func TestContentPlaintextRefused(t *testing.T) {
	f := newContentFixture(t)
	f.setState(t, f.o, store.ContentOn)
	const want = "is refused in store"
	refused(t, "messages", f.try(t, plainRowSQL, contentSHA(10), f.own), "plaintext content in messages "+want)
	refused(t, "messages turned plaintext", f.try(t, `UPDATE messages SET crypt_version = 0, crypt_key_id = NULL,
		sealed_meta = NULL, sealed_body = NULL, tokens = NULL, reference_tags = NULL, subject = 'zäqmarker'
		WHERE sha256 = $1`, contentSHA(shaSealed)), "plaintext content in messages "+want)
	refused(t, "attachment_texts", f.try(t, plainTextSQL, contentSHA(shaSealed), f.own), "plaintext content in attachment_texts "+want)
	refused(t, "envelopes", f.try(t, plainEnvelopeSQL, f.spareLoc), "plaintext content in envelopes "+want)

	// The group store has no account; the enabling account's store takes
	// plaintext until it is on.
	for what, err := range map[string]error{
		"group messages":         f.try(t, plainRowSQL, contentSHA(11), f.grp),
		"group attachment_texts": f.try(t, plainTextSQL, contentSHA(shaGroup), f.grp),
		"group envelopes":        f.try(t, plainEnvelopeSQL, f.grpLoc),
	} {
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	f.setState(t, f.o, store.ContentEnabling)
	if err := f.try(t, plainRowSQL, contentSHA(10), f.own); err != nil {
		t.Errorf("enabling: %v", err)
	}
	if err := f.try(t, plainEnvelopeSQL, f.spareLoc); err != nil {
		t.Errorf("enabling envelope: %v", err)
	}
}

// TestContentSealedOnlyInAccountStores: a sealed message row, attachment
// text or envelope is refused outside an account's own store: in a
// group's store and in store 0. Counter-proof: let content_form_guard
// accept every sealed row (drop its v > 0 check), and the sealed row in
// the group store commits: the test fails at "group messages".
func TestContentSealedOnlyInAccountStores(t *testing.T) {
	f := newContentFixture(t)
	const want = "is only stored in an account's own store"
	refused(t, "group messages", f.try(t, sealedRowSQL, contentSHA(20), f.grp), "a sealed row of messages "+want)
	refused(t, "store 0 messages", f.try(t, sealedRowSQL, contentSHA(21), 0), "a sealed row of messages "+want)
	refused(t, "group attachment_texts", f.try(t, sealedTextSQL, contentSHA(shaGroup), f.grp), "a sealed row of attachment_texts "+want)
	refused(t, "group envelopes", f.try(t, sealedEnvelopeSQL, f.grpLoc), "a sealed row of envelopes "+want)
	// The plaintext columns of a sealed row are empty (the form checks).
	for what, sql := range map[string]string{
		"sealed messages with a subject": `INSERT INTO messages (sha256, size, stored_path, store_id, subject, crypt_version, crypt_key_id, sealed_meta, tokens, reference_tags)
			VALUES ($1, 1, 's', $2, 'zäqmarker', 1, 1, '\x01', '', '{}')`,
		"plaintext messages with a seal": `INSERT INTO messages (sha256, size, stored_path, store_id, sealed_meta)
			VALUES ($1, 1, 's', $2, '\x01')`,
		"sealed version 2": `INSERT INTO messages (sha256, size, stored_path, store_id, crypt_version, crypt_key_id, sealed_meta, tokens, reference_tags)
			VALUES ($1, 1, 's', $2, 2, 1, '\x01', '', '{}')`,
	} {
		if err := f.try(t, sql, contentSHA(22), f.own); sqlStateOf(err) != "23514" || !strings.Contains(err.Error(), "messages_crypt_form_check") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := f.try(t, `UPDATE attachment_texts SET filename = 'zäqmarker.pdf' WHERE message_sha256 = $1`, contentSHA(shaSealed)); sqlStateOf(err) != "23514" ||
		!strings.Contains(err.Error(), "attachment_texts_crypt_form_check") {
		t.Errorf("sealed attachment text with a file name: %v", err)
	}
	if err := f.try(t, `UPDATE envelopes SET helo = 'mx' WHERE location_id = $1`, f.sealedLoc); sqlStateOf(err) != "23514" ||
		!strings.Contains(err.Error(), "envelopes_crypt_form_check") {
		t.Errorf("sealed envelope with a HELO: %v", err)
	}
}

// TestContentStoreChangeRefused: a sealed message row and a sealed
// attachment text never change store (their values are bound to it), and
// neither does a location whose envelope is sealed. Counter-proofs: drop
// the store change branch of content_row_guard, and the row's move fails
// only later, in messages_storage_guard, with another message: the test
// fails at "sealed message"; drop message_locations_content_guard, and the
// location's move fails at its holding instead: the test fails at
// "location".
func TestContentStoreChangeRefused(t *testing.T) {
	f := newContentFixture(t)
	refused(t, "sealed message", f.try(t, `UPDATE messages SET store_id = $2 WHERE sha256 = $1`, contentSHA(shaSealed), f.grp),
		"a sealed row of messages never changes store")
	refused(t, "sealed attachment text", f.try(t, `UPDATE attachment_texts SET store_id = $2 WHERE message_sha256 = $1`, contentSHA(shaSealed), f.grp),
		"a sealed row of attachment_texts never changes store")
	refused(t, "location", f.try(t, `UPDATE message_locations SET store_id = $2 WHERE id = $1`, f.sealedLoc, f.grp),
		fmt.Sprintf("location %d has a sealed envelope and never changes store", f.sealedLoc))
}

// TestContentFormWaitsForSwitch: the form check locks the account FOR KEY
// SHARE, so it is serialized with the end of a switch (FOR UPDATE, part
// 3). A plaintext insert that starts while the switch holds the account
// waits, then sees on and is refused; and a plaintext insert in flight
// makes the switch wait until it commits, so the switch then sees the
// row. Counter-proof: drop FOR KEY SHARE from content_store_on, and the
// insert does not wait: the test fails at "the insert waits".
func TestContentFormWaitsForSwitch(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	f.setState(t, f.o, store.ContentEnabling)
	sw, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sw.Rollback(ctx) }()
	if _, err := sw.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, f.o); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.Exec(ctx, `UPDATE accounts SET content_encryption = 'on' WHERE id = $1`, f.o); err != nil {
		t.Fatal(err)
	}
	writer, watcher := connect(t, f.url), connect(t, f.url)
	done := make(chan error, 1)
	go func() {
		_, err := writer.Exec(ctx, plainRowSQL, contentSHA(30), f.own)
		done <- err
	}()
	waitForLockWait(t, watcher, done)
	if err := sw.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	refused(t, "the insert waits", <-done, "plaintext content in messages is refused in store")

	// The other way round: an insert in flight, then the switch.
	f.setState(t, f.o, store.ContentEnabling)
	ins, err := writer.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ins.Rollback(ctx) }()
	if _, err := ins.Exec(ctx, plainRowSQL, contentSHA(31), f.own); err != nil {
		t.Fatal(err)
	}
	switcher := connect(t, f.url)
	done = make(chan error, 1)
	go func() {
		_, err := switcher.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, f.o)
		done <- err
	}()
	waitForLockWait(t, watcher, done)
	if err := ins.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var plain int
	if err := switcher.QueryRow(ctx, `SELECT count(*) FROM messages WHERE store_id = $1 AND crypt_version = 0`, f.own).Scan(&plain); err != nil || plain != 2 {
		t.Fatalf("the switch sees %d plaintext rows: %v", plain, err)
	}
}

// TestEnvelopeGuardLocksLocation: a sealed envelope locks its location
// FOR SHARE until it commits, so a store change of the location waits
// for it and then finds the sealed envelope. Counter-proof: drop FOR SHARE
// from envelopes_content_guard, and the location's update does not wait:
// the test fails at waitForLockWait ("finished before").
func TestEnvelopeGuardLocksLocation(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	env, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Rollback(ctx) }()
	if _, err := env.Exec(ctx, sealedEnvelopeSQL, f.spareLoc); err != nil {
		t.Fatal(err)
	}
	mover := connect(t, f.url)
	done := make(chan error, 1)
	go func() {
		_, err := mover.Exec(ctx, `UPDATE message_locations SET store_id = $2 WHERE id = $1`, f.spareLoc, f.grp)
		done <- err
	}()
	waitForLockWait(t, connect(t, f.url), done)
	if err := env.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	refused(t, "the move", <-done, fmt.Sprintf("location %d has a sealed envelope", f.spareLoc))
}

// TestAccountStoreForEncrypted: an account inserted with its content
// encryption not off gets its own store, also in a deduplicating group,
// and still enters the group; an account inserted off goes onto the
// group's store, and one without an owner gets its own store either way.
// Counter-proof: drop "AND NOT encrypted" from account_store_for, and the
// encrypted account gets the group's store: the test fails at "encrypted
// in Dedup".
func TestAccountStoreForEncrypted(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	insert := func(name string, owner *int64, state string) int64 {
		t.Helper()
		var id int64
		if err := f.c.QueryRow(ctx, `INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id, content_encryption)
			VALUES ($1, 'h', 993, 'tls', 'u', '\x00', $2, $3) RETURNING id`, name, owner, state).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if sid, own := accountStore(t, f.c, insert("enc", &f.ginaID, store.ContentOn)); !own || sid == f.grp {
		t.Errorf("encrypted in Dedup: store %d, own %v", sid, own)
	}
	if sid, own := accountStore(t, f.c, insert("enabling", &f.ginaID, store.ContentEnabling)); !own || sid == f.grp {
		t.Errorf("enabling in Dedup: store %d, own %v", sid, own)
	}
	if sid, own := accountStore(t, f.c, insert("plain", &f.ginaID, store.ContentOff)); own || sid != f.grp {
		t.Errorf("off in Dedup: store %d, own %v", sid, own)
	}
	if _, own := accountStore(t, f.c, insert("ownerless", nil, store.ContentOn)); !own {
		t.Error("without an owner: not its own store")
	}
	// An encrypted account entering a group that is still open fixes the
	// group's setting, as any account does.
	open, err := f.st.CreateGroupWith(ctx, "Offen", true)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: "uwe", PasswordHash: "h", GroupID: open.ID})
	if err != nil {
		t.Fatal(err)
	}
	insert("first", &u.ID, store.ContentOn)
	if _, fixed, _ := groupSetting(t, f.c, open.ID); !fixed {
		t.Error("the encrypted account did not fix its group's setting")
	}
}

// TestContentKeys: EnsureContentKey creates the first key once, and a new
// one after the keys were retired, never reusing an id; RewrapContentKeys
// stores a new wrapping; the table refuses deletes, a truncate, an id
// change and a retired key coming back. RetireContentKeysUnused refuses,
// changing nothing and naming them, while an account is not off or a
// sealed value exists. Counter-proofs: drop the account check from
// RetireContentKeysUnused (len(accs) > 0), and the keys are retired while
// otto's account is on: the test fails at "account on"; drop the
// content_keys_guard trigger, and the delete commits: the test fails at
// "delete".
func TestContentKeys(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	wraps := 0
	wrap := func(id uint16) (store.WrappedContentKey, error) {
		wraps++
		return store.WrappedContentKey{DataKeyID: 0xabcd, Wrapped: wrappedBytes(byte(id)), Key: newRawKey(t)}, nil
	}
	id, created, err := f.st.EnsureContentKey(ctx, wrap)
	if err != nil || id != 1 || !created || wraps != 1 {
		t.Fatalf("first: %d %v %v (%d wraps)", id, created, err, wraps)
	}
	if id, created, err = f.st.EnsureContentKey(ctx, wrap); err != nil || id != 1 || created || wraps != 1 {
		t.Fatalf("second: %d %v %v (%d wraps)", id, created, err, wraps)
	}
	n, err := f.st.RewrapContentKeys(ctx, func(k store.ContentKey) (store.WrappedContentKey, bool, error) {
		return store.WrappedContentKey{DataKeyID: 0x1234, Wrapped: wrappedBytes(9)}, k.DataKeyID != 0x1234, nil
	})
	if err != nil || n != 1 {
		t.Fatalf("rewrap: %d %v", n, err)
	}
	live, err := f.st.LiveContentKeys(ctx)
	if err != nil || len(live) != 1 || live[0].ID != 1 || live[0].DataKeyID != 0x1234 || live[0].Wrapped[0] != 9 {
		t.Fatalf("live: %+v %v", live, err)
	}

	refused(t, "delete", f.try(t, `DELETE FROM content_keys`), "content keys are never deleted")
	refused(t, "id change", f.try(t, `UPDATE content_keys SET id = 2`), "content keys are never deleted")
	if err := f.try(t, `TRUNCATE content_keys`); err == nil {
		t.Error("truncate commits")
	}
	if err := f.try(t, `UPDATE content_keys SET wrapped = NULL`); sqlStateOf(err) != "23514" {
		t.Errorf("cleared without retiring: %v", err)
	}

	// In use: a sealed row, then otto's account on without one.
	_, err = f.st.RetireContentKeysUnused(ctx)
	var inUse *store.ContentInUseError
	if !errors.As(err, &inUse) || len(inUse.Accounts) != 0 || !slices.Equal(inUse.Tables, []string{"messages", "attachment_texts", "envelopes"}) ||
		!strings.Contains(err.Error(), "sealed values exist in messages, attachment_texts, envelopes") {
		t.Fatalf("sealed rows: %v", err)
	}
	// Gone, bypassing the deletion guards (a superuser's test database).
	f.exec(t, `SET session_replication_role = replica`)
	f.exec(t, `DELETE FROM envelopes`)
	f.exec(t, `DELETE FROM attachment_texts`)
	f.exec(t, `DELETE FROM message_locations WHERE message_sha256 = $1`, contentSHA(shaSealed))
	f.exec(t, `DELETE FROM messages WHERE sha256 = $1`, contentSHA(shaSealed))
	f.exec(t, `SET session_replication_role = DEFAULT`)
	f.setState(t, f.o, store.ContentOn)
	_, err = f.st.RetireContentKeysUnused(ctx)
	if !errors.As(err, &inUse) || len(inUse.Accounts) != 1 || inUse.Accounts[0].Name != "o" || inUse.Accounts[0].Owner != "otto" ||
		!strings.Contains(err.Error(), `"o" of otto (on)`) || len(inUse.Tables) != 0 {
		t.Fatalf("account on: %v", err)
	}
	if live, _ := f.st.LiveContentKeys(ctx); len(live) != 1 {
		t.Fatalf("a refusal retired keys: %+v", live)
	}
	f.setState(t, f.o, store.ContentOff)
	if n, err := f.st.RetireContentKeysUnused(ctx); err != nil || n != 1 {
		t.Fatalf("retire: %d %v", n, err)
	}
	if live, _ := f.st.LiveContentKeys(ctx); len(live) != 0 {
		t.Fatalf("live after retiring: %+v", live)
	}
	refused(t, "retired key back", f.try(t, `UPDATE content_keys SET retired_at = NULL, wrapped = $1, data_key_id = 1`, wrappedBytes(1)),
		"a retired key stays retired")
	if id, created, err = f.st.EnsureContentKey(ctx, wrap); err != nil || id != 2 || !created {
		t.Fatalf("after retiring: %d %v %v", id, created, err)
	}
}

// wrappedBytes is a stand-in for a wrapped content key of the right length.
func wrappedBytes(b byte) []byte {
	w := make([]byte, 60)
	w[0] = b
	return w
}

// migrateDownTo rolls the newest migrations back, one per name, each of
// which must be the one rolled back. Migrations newer than the first name
// go first (storetest.DownAbove), so that the test does not depend on the
// migrations added after it.
func migrateDownTo(t *testing.T, st *store.Store, names ...string) {
	t.Helper()
	if len(names) > 0 {
		v, err := strconv.ParseInt(names[0][:5], 10, 64)
		if err != nil {
			t.Fatalf("migration name %q: %v", names[0], err)
		}
		storetest.DownAbove(t, st, v)
	}
	for _, want := range names {
		if m, err := st.MigrateDown(context.Background()); err != nil || !strings.Contains(m, want) {
			t.Fatalf("down to before %s: %s %v", want, m, err)
		}
	}
}

// schemaOf describes the tables 00053 changes: columns, constraints,
// indexes and triggers, and the functions of the schema.
func schemaOf(t *testing.T, c *pgx.Conn) []string {
	t.Helper()
	rows, err := c.Query(context.Background(), `
		SELECT 'column ' || attrelid::regclass || '.' || attname || ' ' || format_type(atttypid, atttypmod) || ' ' || attnotnull
		FROM pg_attribute WHERE attrelid IN ('messages'::regclass, 'attachment_texts'::regclass, 'envelopes'::regclass,
			'accounts'::regclass, 'message_locations'::regclass) AND attnum > 0 AND NOT attisdropped
		UNION ALL
		SELECT 'constraint ' || conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) || ' ' || convalidated
		FROM pg_constraint WHERE conrelid IN ('messages'::regclass, 'attachment_texts'::regclass, 'envelopes'::regclass, 'accounts'::regclass)
		UNION ALL
		SELECT 'index ' || indexdef FROM pg_indexes WHERE tablename IN ('messages', 'attachment_texts', 'envelopes', 'accounts')
		UNION ALL
		SELECT 'trigger ' || tgrelid::regclass || ' ' || tgname || ' ' || tgfoid::regprocedure FROM pg_trigger
		WHERE NOT tgisinternal AND tgrelid IN ('messages'::regclass, 'attachment_texts'::regclass, 'envelopes'::regclass,
			'accounts'::regclass, 'message_locations'::regclass)
		UNION ALL
		SELECT 'function ' || oid::regprocedure || ' ' || md5(prosrc) FROM pg_proc WHERE pronamespace = 'public'::regnamespace
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestContentEncryptionMigration: 00053 goes down and up again over an
// archive with rows in each of the three tables, which keep their content;
// down leaves the schema exactly as before (columns, constraints, indexes,
// triggers and functions), and refuses, changing nothing, while a sealed
// row, a content key or an account that is not off exists. Up validates
// the form checks and rebuilds the thread index on the new key.
// Counter-proof: drop the sealed-row check from the Down section, and the
// rollback with a sealed row succeeds: the test fails at "down with a
// sealed row".
func TestContentEncryptionMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	// An archive as 1.9.0 to 00052 leave it: one account on its own store
	// with a message, an attachment text and an envelope. The account is
	// created first: CreateAccount reads the columns of today's schema.
	u, err := st.CreateUser(ctx, "anna", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Kind: store.KindImport, Name: "a", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	migrateDownTo(t, st, "00055_content_encryption_rights", "00054_content_crypt", "00053_content_encryption")
	before := schemaOf(t, c)
	sid, err := st.AccountStoreID(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	fo, err := st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{plainRowSQL, plainTextSQL} {
		if _, err := c.Exec(ctx, q, contentSHA(1), sid); err != nil {
			t.Fatal(err)
		}
	}
	var loc int64
	if err := c.QueryRow(ctx, `INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, store_id)
		VALUES ($1, $2, 1, 1, $3) RETURNING id`, contentSHA(1), fo.ID, sid).Scan(&loc); err != nil {
		t.Fatal(err)
	}
	// The schema before 00058: envelopes have no address keys.
	if _, err := c.Exec(ctx, `INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, helo)
		VALUES ($1, 'a@example.com', '{b@example.com}', 'b@example.com', 'mx')`, loc); err != nil {
		t.Fatal(err)
	}
	content := func() string {
		t.Helper()
		var s string
		if err := c.QueryRow(ctx, `SELECT m.subject || '|' || m.body_text || '|' || x.body_text || '|' || e.mail_from || '|' || e.rcpt_text
			FROM messages m JOIN attachment_texts x ON x.message_sha256 = m.sha256 JOIN message_locations l ON l.message_sha256 = m.sha256
			JOIN envelopes e ON e.location_id = l.id`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	want := content()

	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var unvalidated int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname LIKE '%crypt_form_check' AND convalidated`).Scan(&unvalidated); err != nil || unvalidated != 3 {
		t.Fatalf("validated form checks: %d %v", unvalidated, err)
	}
	var def string
	if err := c.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'messages_thread_idx'`).Scan(&def); err != nil ||
		!strings.Contains(def, "COALESCE(thread_id, thread_tag, (sha256)::text)") {
		t.Fatalf("thread index: %s %v", def, err)
	}
	var crypt string
	if err := c.QueryRow(ctx, `SELECT m.crypt_version || a.content_encryption || x.crypt_version || e.crypt_version
		FROM messages m, accounts a, attachment_texts x, envelopes e`).Scan(&crypt); err != nil || crypt != "0off00" {
		t.Fatalf("defaults: %q %v", crypt, err)
	}
	if got := content(); got != want {
		t.Fatalf("content after up: %q, want %q", got, want)
	}

	// Down refuses while anything of content encryption exists (00054,
	// the switch, goes down first).
	migrateDownTo(t, st, "00055_content_encryption_rights", "00054_content_crypt")
	for what, setup := range map[string][2]string{
		"down with a sealed row": {`INSERT INTO messages (sha256, size, stored_path, store_id, crypt_version, crypt_key_id, sealed_meta, tokens, reference_tags)
			VALUES ('` + contentSHA(2) + `', 1, 's', ` + fmt.Sprint(sid) + `, 1, 1, '\x01', '', '{}')`, "sealed content exists"},
		"down with a content key": {`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, '\x` + strings.Repeat("00", 60) + `')`, "content keys exist"},
		"down with an account on": {`UPDATE accounts SET content_encryption = 'on'`, "content encryption is not off"},
	} {
		if _, err := c.Exec(ctx, setup[0]); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if m, err := st.MigrateDown(ctx); err == nil || !strings.Contains(err.Error(), setup[1]) {
			t.Errorf("%s: %s %v", what, m, err)
		}
		if _, err := c.Exec(ctx, `SET session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		for _, undo := range []string{`DELETE FROM messages WHERE crypt_version > 0`, `DELETE FROM content_keys`, `UPDATE accounts SET content_encryption = 'off'`} {
			if _, err := c.Exec(ctx, undo); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.Exec(ctx, `SET session_replication_role = DEFAULT`); err != nil {
			t.Fatal(err)
		}
	}

	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00053_content_encryption") {
		t.Fatalf("down: %s %v", m, err)
	}
	if after := schemaOf(t, c); !slices.Equal(after, before) {
		for _, l := range after {
			if !slices.Contains(before, l) {
				t.Errorf("after down only: %s", l)
			}
		}
		for _, l := range before {
			if !slices.Contains(after, l) {
				t.Errorf("before up only: %s", l)
			}
		}
	}
	if got := content(); got != want {
		t.Fatalf("content after down: %q, want %q", got, want)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
