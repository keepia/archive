package archive_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobcrypt"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
)

// Content keys (#22, part 1a): created under the current data key, opened
// at every start that asks for them, refused at a start when one does not
// unwrap, rewrapped by rekey before the old data key goes, and retired by
// `encryption disable`, which refuses while content encryption is in use.

func connectURL(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// contentStart opens encryption at rest with the content keys, as the
// commands do.
func (e *archiveEnv) contentStart(role archive.AtRestRole, kek []byte) (*archive.AtRest, error) {
	e.t.Helper()
	blobs := e.blobs
	if role == archive.RoleReader {
		blobs = nil // a reader of the database only (hold add, retention ...)
	}
	a, err := archive.OpenAtRest(e.ctx, e.st, blobs, archive.AtRestOptions{
		DataDir: e.data, KEK: kek, Role: role, Command: "serve", Logger: quiet, ContentKeys: true,
	})
	if err == nil {
		e.t.Cleanup(a.Close)
	}
	return a, err
}

func testBinding(t *testing.T, store int64) contentcrypt.Binding {
	t.Helper()
	b, err := contentcrypt.MessageBinding("sealed_meta", store, strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestContentKeysAtStart: without content keys a start opens an empty
// set; the first key is created under the current data key and opened by
// every later start, writers and readers alike, and the next call finds
// it. A content key that the keyring cannot unwrap, because its data key
// is not in the keyring or its wrapped form was changed, refuses the
// start, naming the content key and the data key, never a key; verify
// without the archive key still starts. Counter-proof: let
// OpenContentKeys skip a key that does not unwrap (continue instead of
// the ContentKeyError), and the start succeeds: the test fails at "data
// key not in the keyring".
func TestContentKeysAtStart(t *testing.T) {
	e, url := newAtRestEnv(t)
	e.sid = e.storeOf(e.acc)
	c := connectURL(t, url)
	kek := e.encryption(store.BlobOn)
	a, err := e.contentStart(archive.RoleWriter, kek)
	if err != nil {
		t.Fatal(err)
	}
	if a.ContentKeys == nil || len(a.ContentKeys.IDs()) != 0 {
		t.Fatalf("no content keys: %v", a.ContentKeys.IDs())
	}
	id, err := archive.EnsureContentKey(e.ctx, e.st, a.Keyring)
	if err != nil || id != 1 {
		t.Fatalf("first content key: %d %v", id, err)
	}
	live, err := e.st.LiveContentKeys(e.ctx)
	if err != nil || len(live) != 1 || live[0].DataKeyID != a.Keyring.CurrentKey() {
		t.Fatalf("live %+v %v", live, err)
	}
	a.Close()

	b := testBinding(t, e.sid)
	var sealed []byte
	for _, role := range []archive.AtRestRole{archive.RoleWriter, archive.RoleReader, archive.RoleVerify} {
		a, err := e.contentStart(role, kek)
		if err != nil {
			t.Fatalf("role %d: %v", role, err)
		}
		if !slices.Equal(a.ContentKeys.IDs(), []uint16{1}) || a.ContentKeys.Current() != 1 {
			t.Fatalf("role %d: keys %v", role, a.ContentKeys.IDs())
		}
		if sealed == nil {
			if sealed, err = a.ContentKeys.Seal(b, []byte("zäqmarker")); err != nil {
				t.Fatal(err)
			}
		} else if plain, err := a.ContentKeys.Open(b, sealed); err != nil || string(plain) != "zäqmarker" {
			t.Fatalf("role %d opens %q %v", role, plain, err)
		}
		if id, err := archive.EnsureContentKey(e.ctx, e.st, a.Keyring); err != nil || id != 1 {
			t.Fatalf("again: %d %v", id, err)
		}
		a.Close()
	}

	// A content key that does not unwrap refuses every start.
	refuse := func(what, want string) {
		t.Helper()
		for _, role := range []archive.AtRestRole{archive.RoleWriter, archive.RoleReader, archive.RoleVerify} {
			_, err := e.contentStart(role, kek)
			var ck *archive.ContentKeyError
			if !errors.As(err, &ck) || ck.ID != 1 || !strings.Contains(err.Error(), "content key 1 cannot be opened") ||
				!strings.Contains(err.Error(), want) {
				t.Fatalf("%s, role %d: %v", what, role, err)
			}
			if strings.Contains(err.Error(), base64.StdEncoding.EncodeToString(kek)) {
				t.Fatalf("%s: the error holds the archive key", what)
			}
		}
	}
	if _, err := c.Exec(e.ctx, `UPDATE content_keys SET data_key_id = 7`); err != nil {
		t.Fatal(err)
	}
	refuse("data key not in the keyring", "data key 00000007, which the keyring does not hold")
	if _, err := c.Exec(e.ctx, `UPDATE content_keys SET data_key_id = $1, wrapped = set_byte(wrapped, 20, get_byte(wrapped, 20) # 1)`,
		int64(live[0].DataKeyID)); err != nil {
		t.Fatal(err)
	}
	refuse("changed wrapped form", fmt.Sprintf("the content key does not unwrap: content key 1 under data key %08x", live[0].DataKeyID))
	// A refused writer released its lock: a writer without content keys
	// starts.
	w, err := e.atRest(archive.RoleWriter, kek, nil, nil)
	if err != nil {
		t.Fatalf("writer after a refusal: %v", err)
	}
	w.Close()
	// verify without the archive key starts, without the content keys.
	v, err := e.contentStart(archive.RoleVerify, nil)
	if err != nil || v.KeyMissing == nil || v.ContentKeys != nil {
		t.Fatalf("verify without the key: %+v %v", v, err)
	}
}

// TestRekeyRewrapsContentKeys (#22; part 3b): the rekey creates a new
// content key under the new data key, wraps the old one under it before
// the old data key goes, and retires the old one, as no row names it: a
// value sealed under it before no longer opens after the next start, and
// the only live key is the new one under the new data key. Counter-proof:
// drop the new key of store.RekeyContentKeys (newContentKey and the
// reseal): no key is created and the test fails at "result".
func TestRekeyRewrapsContentKeys(t *testing.T) {
	e := newArchiveEnv(t)
	_, kek, ring := e.enabled(3)
	oldKey := ring.CurrentKey()
	if _, err := archive.EnsureContentKey(e.ctx, e.st, ring); err != nil {
		t.Fatal(err)
	}
	before, err := archive.OpenContentKeys(e.ctx, e.st, ring)
	if err != nil {
		t.Fatal(err)
	}
	b := testBinding(t, e.sid)
	sealed, err := before.Seal(b, []byte("vor dem rekey"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res, err := archive.Rekey(e.ctx, e.st, e.newBlobs(), e.rekeyOpts(kek, &out))
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !slices.Equal(res.Deleted, []uint32{oldKey}) || e.hasKey(kek, oldKey) || res.ContentKeyCreated != 2 ||
		res.ContentKeysRewrapped != 1 || res.ContentKeysRetired != 1 || len(res.Resealed) != 0 {
		t.Fatalf("result %+v", res)
	}
	for _, want := range []string{
		fmt.Sprintf("created content key 2 under data key %08x", res.NewKey),
		fmt.Sprintf("rewrapped 1 content key(s) under data key %08x", res.NewKey),
		"retired 1 content key(s) no row uses",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output without %q:\n%s", want, out.String())
		}
	}
	a, err := e.contentStart(archive.RoleWriter, kek)
	if err != nil {
		t.Fatalf("start after the rekey: %v", err)
	}
	if a.ContentKeys.Current() != 2 {
		t.Fatalf("current content key %d", a.ContentKeys.Current())
	}
	if _, err := a.ContentKeys.Open(b, sealed); err == nil {
		t.Fatal("a value sealed under the retired key still opens")
	}
	live, err := e.st.LiveContentKeys(e.ctx)
	if err != nil || len(live) != 1 || live[0].ID != 2 || live[0].DataKeyID != res.NewKey {
		t.Fatalf("live %+v %v", live, err)
	}
}

// TestRekeyRerunNamesDamagedContentKey: a rerun finds the content key the
// interrupted rekey made under the current data key already. When that key
// does not unwrap, the rerun stops and names it, instead of ending the
// rekey and leaving the finding to the next start. Counter-proof: in
// rekeyContentKeys, return a key under the current data key before the
// error of unwrapContentKey is checked: the rerun ends without an error.
func TestRekeyRerunNamesDamagedContentKey(t *testing.T) {
	e, url := newAtRestEnv(t)
	e.sid = e.storeOf(e.acc)
	c := connectURL(t, url)
	_, kek, ring := e.enabled(1)
	if _, err := archive.EnsureContentKey(e.ctx, e.st, ring); err != nil {
		t.Fatal(err)
	}
	interrupt := errors.New("interrupted")
	opts := e.rekeyOpts(kek, nil)
	opts.AfterFinalFile = func() error { return interrupt }
	if _, err := archive.Rekey(e.ctx, e.st, e.newBlobs(), opts); !errors.Is(err, interrupt) {
		t.Fatalf("interrupted rekey: %v", err)
	}
	damage := func() {
		t.Helper()
		if _, err := c.Exec(e.ctx, `UPDATE content_keys SET wrapped = set_byte(wrapped, 20, get_byte(wrapped, 20) # 1) WHERE id = 2`); err != nil {
			t.Fatal(err)
		}
	}
	damage()
	_, err := archive.Rekey(e.ctx, e.st, e.newBlobs(), e.rekeyOpts(kek, nil))
	if ck, ok := errors.AsType[*archive.ContentKeyError](err); !ok || ck.ID != 2 {
		t.Fatalf("rerun with a damaged content key: %v, want a ContentKeyError of key 2", err)
	}
	if r := e.row(); r.State != store.BlobRekeying {
		t.Fatalf("state after the refused rerun: %s", r.State)
	}
	damage() // the same bit again: undone
	if _, err := archive.Rekey(e.ctx, e.st, e.newBlobs(), e.rekeyOpts(kek, nil)); err != nil {
		t.Fatalf("rerun with the key restored: %v", err)
	}
	if r := e.row(); r.State != store.BlobOn {
		t.Fatalf("state after the rerun: %s", r.State)
	}
}

// TestDisableRefusesContentEncryption: `encryption disable` refuses while
// an account's content encryption is not off, naming it, and while a
// sealed value exists, naming the table; it changes nothing then.
// It refuses too while a group's encryption default is on, naming the
// group. Otherwise it turns encryption at rest off and retires the
// content keys. Counter-proofs: drop the CheckContentUnused call from
// convertArchive, and encryption at rest goes off with the account on:
// the test fails at "account on"; drop the group defaults from
// contentInUse: the test fails at "group default on".
func TestDisableRefusesContentEncryption(t *testing.T) {
	e, url := newAtRestEnv(t)
	e.sid = e.storeOf(e.acc)
	c := connectURL(t, url)
	msgs := e.seed(2)
	kek, ring := e.keygen()
	if _, err := archive.Enable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureContentKey(e.ctx, e.st, ring); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := c.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	unchanged := func(what string) {
		t.Helper()
		if r := e.row(); r.State != store.BlobOn {
			t.Fatalf("%s: state %s", what, r.State)
		}
		if plain, enc := e.forms(); plain != 0 || enc != len(msgs) {
			t.Fatalf("%s: %d plaintext, %d encrypted files", what, plain, enc)
		}
		if live, _ := e.st.LiveContentKeys(e.ctx); len(live) != 1 {
			t.Fatalf("%s: live content keys %+v", what, live)
		}
	}

	exec(`UPDATE accounts SET content_encryption = 'on' WHERE id = $1`, e.acc.ID)
	_, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil))
	var inUse *store.ContentInUseError
	if !errors.As(err, &inUse) || !strings.Contains(err.Error(), `"mail" of anna (on)`) ||
		!strings.Contains(err.Error(), "switch the content encryption of every account off first") {
		t.Fatalf("account on: %v", err)
	}
	unchanged("account on")

	exec(`UPDATE accounts SET content_encryption = 'off' WHERE id = $1`, e.acc.ID)
	exec(`INSERT INTO messages (sha256, size, stored_path, store_id, crypt_version, crypt_key_id, sealed_meta, tokens, reference_tags)
		VALUES ($1, 1, 's', $2, 1, 1, '\x01', '', '{}')`, strings.Repeat("ab", 32), e.sid)
	if _, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil)); !errors.As(err, &inUse) ||
		!strings.Contains(err.Error(), "sealed values exist in messages") {
		t.Fatalf("sealed row: %v", err)
	}
	unchanged("sealed row")

	exec(`SET session_replication_role = replica`)
	exec(`DELETE FROM messages WHERE crypt_version > 0`)
	exec(`SET session_replication_role = DEFAULT`)
	// A group's encryption default on (#22, part 3b) would give the next
	// account content encryption: refused, naming the group.
	exec(`UPDATE customer_groups SET encryption_default = true WHERE name = 'Default'`)
	if _, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil)); !errors.As(err, &inUse) ||
		!strings.Contains(err.Error(), `the encryption default of these customer groups is on (./archivum group set-encryption NAME --default off): "Default"`) ||
		!strings.Contains(err.Error(), "every group's encryption default") {
		t.Fatalf("group default on: %v", err)
	}
	unchanged("group default on")
	exec(`UPDATE customer_groups SET encryption_default = false`)
	var out bytes.Buffer
	if _, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, &out)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if r := e.row(); r.State != store.BlobOff {
		t.Fatalf("state %s", r.State)
	}
	if live, err := e.st.LiveContentKeys(e.ctx); err != nil || len(live) != 0 {
		t.Fatalf("live content keys after disable: %+v %v", live, err)
	}
	if !strings.Contains(out.String(), "retired 1 content key(s)") {
		t.Errorf("output:\n%s", out.String())
	}
}

// TestRunningWriterGetsNewContentKey (#22, part 3a): a writer started
// before the first content key existed (as a running serve or worker when
// the operator switches an account on) loads the key once a row under it
// is written or read: a message saved into the switched account is
// sealed, and its content opens. Counter-proof: drop the
// SetContentKeyLoader call from OpenAtRest: the save fails with no content
// key (in e.save).
func TestRunningWriterGetsNewContentKey(t *testing.T) {
	e, url := newAtRestEnv(t)
	e.sid = e.storeOf(e.acc)
	c := connectURL(t, url)
	kek := e.encryption(store.BlobOn)
	w, err := e.contentStart(archive.RoleWriter, kek)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.ContentKeys.IDs()) != 0 {
		t.Fatalf("keys at the start: %v", w.ContentKeys.IDs())
	}
	// The command line switches with a keyring of its own.
	cli, err := e.contentStart(archive.RoleReader, kek)
	if err != nil {
		t.Fatal(err)
	}
	sw, err := archive.SwitchContentEncryption(e.ctx, e.st, cli.Keyring, e.acc.ID, true)
	if err != nil || !sw.KeyCreated {
		t.Fatalf("switch: %+v %v", sw, err)
	}
	cli.Close()
	e.save(e.folder, 1, "Subject: Zäpfneu\r\n\r\nÄrgerinhalt\r\n")
	var v, k int
	if err := c.QueryRow(e.ctx, `SELECT crypt_version, coalesce(crypt_key_id, 0) FROM messages WHERE store_id = $1`, e.sid).Scan(&v, &k); err != nil || v != 1 || k != 1 {
		t.Fatalf("row: version %d key %d %v", v, k, err)
	}
}

// TestDisableWithoutKeyKeepsContentKeys: `encryption disable` without the
// archive key, or with a wrong one, fails before it retires a content key
// (#109, build note on the order; #110, plan section 13). Counter-proofs:
// move the KEK check after RetireContentKeysUnused again: the live content
// key is gone, at "live content keys"; retire the content keys before
// needKeyring opens the keyring (RetireContentKeysUnused right after
// CheckContentUnused in convert): the wrong key retires it, at "live
// content keys after a wrong archive key".
func TestDisableWithoutKeyKeepsContentKeys(t *testing.T) {
	e, _ := newAtRestEnv(t)
	e.sid = e.storeOf(e.acc)
	e.seed(1)
	kek, ring := e.keygen()
	if _, err := archive.Enable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureContentKey(e.ctx, e.st, ring); err != nil {
		t.Fatal(err)
	}
	wrong, err := blobcrypt.GenerateKEK()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(wrong, nil)); err == nil {
		t.Fatal("disable with a wrong archive key succeeded")
	}
	if live, err := e.st.LiveContentKeys(e.ctx); err != nil || len(live) != 1 {
		t.Fatalf("live content keys after a wrong archive key: %+v %v", live, err)
	}
	if _, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(nil, nil)); err == nil {
		t.Fatal("disable without the archive key succeeded")
	}
	if live, err := e.st.LiveContentKeys(e.ctx); err != nil || len(live) != 1 {
		t.Fatalf("live content keys: %+v %v", live, err)
	}
}

// TestAnnotationsThroughRekeyAndDisable (pklnx/archivum#269, part 2): with
// real keys, a user's tags and note are sealed with the first content key,
// are under the new one after a rekey, without an encrypted account, and in
// plaintext after `encryption disable`. A damaged entry stops the disable,
// which names its user and message and changes nothing; so does a content
// key that does not open. verify lists a damaged entry and one in plaintext
// the same way. Counter-proofs: leave OpenContentKeys out of the disable
// (convertArchive): every entry stops it; leave the UserID case out of
// checkContent: the findings name no user.
func TestAnnotationsThroughRekeyAndDisable(t *testing.T) {
	e, url := newAtRestEnv(t)
	e.sid = e.storeOf(e.acc)
	c := connectURL(t, url)
	e.seed(1)
	kek, ring := e.keygen()
	if _, err := archive.Enable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil)); err != nil {
		t.Fatal(err)
	}
	str := func(sql string, args ...any) (s string) {
		t.Helper()
		if err := c.QueryRow(e.ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := c.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const form = `SELECT string_agg(coalesce(crypt_key_id, 0) || ':' || coalesce(tags::text, '') || coalesce(note, ''), ' ' ORDER BY sha256) FROM message_annotations`
	exec(`INSERT INTO message_annotations (user_id, sha256, version, note_version, size, tags, note)
		SELECT $1, repeat(x, 64), gen_random_uuid(), gen_random_uuid(), 9, '{b,a}', 'note ' || x FROM unnest('{a,b}'::text[]) x`, e.user.ID)
	if _, err := archive.EnsureContentKey(e.ctx, e.st, ring); err != nil {
		t.Fatal(err)
	}
	if got := str(form); got != "1: 1:" {
		t.Fatalf("after the first key: %q", got)
	}
	res, err := archive.Rekey(e.ctx, e.st, e.newBlobs(), e.rekeyOpts(kek, nil))
	if err != nil || res.ContentKeyCreated != 2 || res.ContentKeysRetired != 1 {
		t.Fatalf("rekey: %+v %v", res, err)
	}
	if got := str(form); got != "2: 2:" {
		t.Fatalf("after the rekey: %q", got)
	}

	damage := func() {
		exec(`UPDATE message_annotations SET sealed = set_byte(sealed, 40, get_byte(sealed, 40) # 1) WHERE sha256 = repeat('b', 64)`)
	}
	who := fmt.Sprintf("of user %d on message %s", e.user.ID, strings.Repeat("b", 64))
	damage()
	a, err := e.contentStart(archive.RoleVerify, kek)
	if err != nil {
		t.Fatal(err)
	}
	e.st.SetContentKeys(a.ContentKeys)
	exec(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, repeat('c', 64), gen_random_uuid(), 1, '{x}')`, e.user.ID)
	_, found := e.verify(archive.VerifyOptions{Encryption: store.BlobOn})
	if f := found[store.ContentUnreadable]; len(f) != 1 || !strings.Contains(f[0].Detail, "message_annotations "+who) {
		t.Errorf("verify, damaged: %+v", f)
	}
	if f := found[store.ContentPlaintext]; len(f) != 1 || !strings.Contains(f[0].Detail, "message_annotations "+strings.ReplaceAll(who, "b", "c")) {
		t.Errorf("verify, plaintext: %+v", f)
	}
	a.Close()
	exec(`DELETE FROM message_annotations WHERE sha256 = repeat('c', 64)`)

	stopped := func(what, want string) {
		t.Helper()
		_, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
		if got := str(form); got != "2: 2:" || e.row().State != store.BlobOn {
			t.Errorf("%s: %q, encryption at rest %s", what, got, e.row().State)
		}
	}
	stopped("a damaged entry", who)
	damage()                 // back
	e.st.SetContentKeys(nil) // as in a new process
	exec(`UPDATE content_keys SET wrapped = set_byte(wrapped, 40, get_byte(wrapped, 40) # 1) WHERE id = 2`)
	stopped("a damaged key", "content key 2 cannot be opened")
	exec(`UPDATE content_keys SET wrapped = set_byte(wrapped, 40, get_byte(wrapped, 40) # 1) WHERE id = 2`)
	if _, err := archive.Disable(e.ctx, e.st, e.newBlobs(), e.convertOpts(kek, nil)); err != nil {
		t.Fatal(err)
	}
	if got := str(form); got != "0:{b,a}note a 0:{b,a}note b" {
		t.Errorf("after the disable: %q", got)
	}
}
