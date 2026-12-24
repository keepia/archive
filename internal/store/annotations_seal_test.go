package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The sealing of users' own tags and notes (pklnx/archivum#269, part 2).

// sealWorld is an offlineWorld with encryption at rest on and no content
// key yet. alice has the account mail with messages 1 to 4 on a store of
// its own, and notes on 1 to 3.
type sealWorld struct {
	*offlineWorld
	alice  *store.User
	mail   *store.Account
	k1, k2 []byte
}

func newSealWorld(t *testing.T) *sealWorld {
	t.Helper()
	w := &sealWorld{offlineWorld: newOfflineWorld(t), k1: newRawKey(t), k2: newRawKey(t)}
	w.exec(`INSERT INTO blob_encryption (state, generation, keyring, keyring_id, keyring_generation, current_key)
		VALUES ('on', 1, '\x00', repeat('0', 32), 1, 1)`)
	w.loads(w.st, w.k1)
	w.alice = w.user("alice")
	var inbox *store.Folder
	w.mail, inbox = w.imap(w.alice, "mail")
	for n := range 4 {
		w.save(inbox, n+1)
	}
	for n := range 3 {
		w.note(w.alice.ID, n+1, fmt.Sprint("note ", n+1))
	}
	return w
}

// loads lets st open the content keys 1 and up once it meets them.
func (w *sealWorld) loads(st *store.Store, keys ...[]byte) {
	st.SetContentKeyLoader(func(context.Context) (*contentcrypt.Keys, error) { return rawKeys(w.t, keys...), nil })
}

// on switches the content encryption of mail on; wrap makes the first key.
func (w *sealWorld) on(st *store.Store, wrap store.ContentKeyWrap) error {
	_, err := st.SwitchContentEncryption(w.ctx, w.mail.ID, true, wrap)
	return err
}

// groupOn sets the encryption default of alice's group.
func (w *sealWorld) groupOn(st *store.Store, wrap store.ContentKeyWrap) error {
	_, err := st.SetGroupEncryption(w.ctx, w.group(), store.GroupEncryptionDefault, true, wrap)
	return err
}

func (w *sealWorld) group() int64 {
	w.t.Helper()
	var id int64
	w.must(w.c.QueryRow(w.ctx, `SELECT group_id FROM users WHERE id = $1`, w.alice.ID).Scan(&id))
	return id
}

// forms are all entries as "hash digits 3 and 4:key", 0 for plaintext.
func (w *sealWorld) forms() string {
	w.t.Helper()
	return w.str(`SELECT coalesce(string_agg(ltrim(substr(sha256, 60), '0') || ':' || coalesce(crypt_key_id, 0), ' ' ORDER BY user_id, sha256), '') FROM message_annotations`)
}

func (w *sealWorld) liveKeys() string {
	w.t.Helper()
	return w.str(`SELECT count(*) FROM content_keys WHERE retired_at IS NULL`)
}

func (w *sealWorld) wantForms(what, want string) {
	w.t.Helper()
	if got := w.forms(); got != want {
		w.t.Errorf("%s: entries %q, want %q", what, got, want)
	}
}

// damage changes a byte of a sealed entry of alice.
func (w *sealWorld) damage(n int) {
	w.t.Helper()
	w.setBack(`UPDATE message_annotations SET sealed = set_byte(sealed, 40, get_byte(sealed, 40) # 1) WHERE user_id = $1 AND sha256 = $2`, w.alice.ID, annotationSHA(n))
}

// noWrap fails the test when a content key is made.
func noWrap(t *testing.T) store.ContentKeyWrap {
	return func(uint16) (store.WrappedContentKey, error) {
		t.Error("a content key was made")
		return store.WrappedContentKey{}, errors.New("no key here")
	}
}

// firstKeys are the two ways of a request to create the first content key.
var firstKeys = map[string]func(*sealWorld, *store.Store, store.ContentKeyWrap) error{
	"account": (*sealWorld).on,
	"group":   (*sealWorld).groupOn,
}

// TestAnnotationMarkers: once a content key is live, the markers in tags
// and notes written before and after it are nowhere in the database or
// an error; they read as before, and after the retirement of the
// keys they are in plaintext again. Counter-proof: leave p.Tags = a.Tags in
// annotationWriter.change for a sealed entry too (and the table's CHECK
// out): the tag marker is found.
func TestAnnotationMarkers(t *testing.T) {
	w := newSealWorld(t)
	marked := func(n int, word string) {
		w.t.Helper()
		r := w.change(w.alice.ID, store.AnnotationChange{SHA256: annotationSHA(n), AddTags: []string{"zäqtag" + word}, Note: &store.NoteChange{Text: "zöqnote" + word}})[0]
		if r.Result != store.AnnotationDone || r.Note != store.NoteOK {
			w.t.Fatalf("message %d: %+v", n, r)
		}
	}
	w.exec(`DELETE FROM message_annotations`)
	marked(1, "before")
	w.must(w.on(w.st, wrapUnder(1, w.k1)))
	marked(2, "after")
	if r := w.change(w.alice.ID, store.AnnotationChange{SHA256: annotationSHA(1), AddTags: []string{"zäqtagagain"}})[0]; len(r.Current.Tags) != 2 {
		t.Errorf("a change of a sealed entry: %+v", r.Current)
	}
	markers := []string{"zäqtagbefore", "zöqnotebefore", "zäqtagafter", "zöqnoteafter", "zäqtagagain"}
	w.damage(2)
	var said []string
	w.must(w.st.CheckContent(w.ctx, func(f store.ContentFinding) { said = append(said, f.Detail) }))
	_, err := w.st.RetireContentKeysUnused(w.ctx)
	if len(said) == 0 || err == nil {
		t.Fatalf("the damaged entry: %q %v", said, err)
	}
	if hits := storetest.FindMarkers(t, w.url, markers, map[string]string{"error": err.Error(), "verify": strings.Join(said, "\n")}); len(hits) != 0 {
		t.Errorf("markers in plaintext: %+v", hits)
	}
	w.damage(2) // back
	as, err := w.st.Annotations(w.ctx, w.alice.ID, []string{annotationSHA(1), annotationSHA(2)})
	w.must(err)
	if got := fmt.Sprintf("%v %s %v %s %v", as.Entries[0].Tags, as.Entries[0].Note, as.Entries[1].Tags, as.Entries[1].Note, as.Unreadable); got !=
		"[zäqtagbefore zäqtagagain] zöqnotebefore [zäqtagafter] zöqnoteafter []" {
		t.Errorf("read: %s", got)
	}
}

// TestFirstKeySealsWaitingWriter: a writer has read that no content key is
// live and is about to write when the first one is created. The key's
// transaction waits for it in pg_locks and then seals its entry too.
// Counter-proofs: leave out TryLockAnnotationTable (the key does not wait);
// read the live key before the lock (TestWriterReadsKeyUnderLock); leave
// out convertAnnotations in newContentKey (plaintext beside a live key).
func TestFirstKeySealsWaitingWriter(t *testing.T) {
	for name, create := range firstKeys {
		t.Run(name, func(t *testing.T) {
			w := newSealWorld(t)
			f := newLockFixtureOn(t, w.st, w.url)
			write := pauseRule{match: func(sql string, _ []any) bool { return strings.Contains(sql, "-- name: SaveAnnotation ") }}
			err1, err2 := f.run(write, func() error {
				_, err := f.traced.ChangeAnnotations(w.ctx, w.alice.ID, []store.AnnotationChange{{SHA256: annotationSHA(4), AddTags: []string{"new"}}})
				return err
			}, func() error { return create(w, w.st, wrapUnder(1, w.k1)) })
			noError(t, "the writer", err1)
			noError(t, "the key", err2)
			w.wantForms("after both", "1:1 2:1 3:1 4:1")
			if got := w.liveKeys(); got != "1" {
				t.Errorf("%s live keys", got)
			}
			if got := w.notes(w.alice.ID); got != "note 1,note 2,note 3," {
				t.Errorf("notes: %q", got)
			}
		})
	}
}

// TestWriterReadsKeyUnderLock: the first content key is created after a
// writer saw what is visible and before its transaction: it writes sealed.
// Counter-proof: read the live key before the transaction and use it in
// changeAnnotations: a plaintext entry beside the key.
func TestWriterReadsKeyUnderLock(t *testing.T) {
	w := newSealWorld(t)
	f := newLockFixtureOn(t, w.st, w.url)
	w.loads(f.traced, w.k1)
	f.whilePaused(pauseRule{match: func(sql string, _ []any) bool { return strings.Contains(sql, "-- name: TryLockAnnotationTable ") }}, func() error {
		r, err := f.traced.ChangeAnnotations(w.ctx, w.alice.ID, []store.AnnotationChange{{SHA256: annotationSHA(4), AddTags: []string{"new"}}})
		if err == nil && r[0].Result != store.AnnotationDone {
			t.Errorf("the write: %+v", r[0])
		}
		return err
	}, func() { w.must(w.on(w.st, wrapUnder(1, w.k1))) })
	w.wantForms("after both", "1:1 2:1 3:1 4:1")
}

// whileSealing creates the first content key with create and calls do while
// its transaction holds the lock on the entries.
func (w *sealWorld) whileSealing(create func(*sealWorld, *store.Store, store.ContentKeyWrap) error, do func()) error {
	return create(w, w.st, func(id uint16) (store.WrappedContentKey, error) {
		do()
		return wrapUnder(1, w.k1)(id)
	})
}

// TestWriterRefusedWhileSealing: a change while the first content key's
// transaction runs is refused at once and writes nothing; reads go on.
// Counter-proof: leave NOWAIT out of TryLockAnnotationTable: the writer
// waits in pg_locks.
func TestWriterRefusedWhileSealing(t *testing.T) {
	for name, create := range firstKeys {
		t.Run(name, func(t *testing.T) {
			w := newSealWorld(t)
			w.must(w.whileSealing(create, func() {
				ctx, cancel := context.WithCancel(w.ctx)
				defer cancel()
				done, res := make(chan struct{}), error(nil)
				go func() {
					defer close(done)
					_, res = w.st.ChangeAnnotations(ctx, w.alice.ID, []store.AnnotationChange{{SHA256: annotationSHA(4), AddTags: []string{"new"}}})
				}()
				if waitLockOrSignal(t, w.c, done) {
					t.Error("the writer waits for a lock")
					cancel()
				}
				<-done
				if !errors.Is(res, store.ErrAnnotationsLocked) {
					t.Errorf("the writer: %v", res)
				}
				if got := w.notes(w.alice.ID); got != "note 1,note 2,note 3" {
					t.Errorf("a read meanwhile: %q", got)
				}
			}))
			w.wantForms("after the key", "1:1 2:1 3:1")
		})
	}
}

// TestGroupDefaultSealsBefore: a group default creates the first content
// key; the note written before is sealed at once, and stays one entry when
// a new account, which is on at once, brings the same message. Counter-
// proof: convert only in FinishContentCrypt (none in newContentKey): the
// note is in plaintext beside a sealed copy.
func TestGroupDefaultSealsBefore(t *testing.T) {
	w := newSealWorld(t)
	w.must(w.groupOn(w.st, wrapUnder(1, w.k1)))
	w.wantForms("after the default", "1:1 2:1 3:1")
	w.st.SetContentKeys(rawKeys(t, w.k1))
	second, inbox := w.imap(w.alice, "second")
	w.save(inbox, 1)
	if got := w.str(`SELECT content_encryption || (SELECT count(*) FROM messages WHERE crypt_version = 1) FROM accounts WHERE id = $1`, second.ID); got != "on1" {
		t.Fatalf("the new account: %s", got)
	}
	w.wantForms("after the account", "1:1 2:1 3:1")
	if got := w.notes(w.alice.ID); got != "note 1,note 2,note 3" {
		t.Errorf("notes: %q", got)
	}
}

// TestUserRemovedWhileSealing: the first content key is being created by a
// switch on that separates an account, which locks its owner's row, while
// an administrator is removed, which locks every administrator's row: the
// removal waits for the entries' table before it takes one. So do the
// sweep and the removal while the entries are being sealed. All finish.
// Counter-proofs: leave LockAnnotationTable out of DeleteUser: a deadlock
// (40P01); take it in the sweep after KeyShareUser: the sweep waits with
// the user's row locked.
func TestUserRemovedWhileSealing(t *testing.T) {
	w := newSealWorld(t)
	w.exec(`UPDATE users SET is_admin = true WHERE id = $1`, w.alice.ID)
	bob := w.user("bob")
	w.exec(`UPDATE users SET is_admin = true WHERE id = $1`, bob.ID)
	w.exec(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, $2, gen_random_uuid(), 1, '{x}')`, bob.ID, annotationSHA(9))
	w.shareStore()
	f := newLockFixtureOn(t, w.st, w.url)
	account := pauseRule{match: func(sql string, _ []any) bool { return strings.Contains(sql, "-- name: LockAccountContent ") }}
	err1, err2 := f.run(account, func() error { return w.on(f.traced, wrapUnder(1, w.k1)) },
		func() error { return w.st.DeleteUser(w.ctx, bob.ID) })
	noError(t, "the switch", err1)
	noError(t, "the removal", err2)
	w.wantForms("after both", "1:1 2:1 3:1")

	w = newSealWorld(t)
	bob = w.user("bob")
	w.exec(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, $2, gen_random_uuid(), 1, '{x}')`, bob.ID, annotationSHA(9))
	swept := make(chan error, 1)
	err := w.whileSealing((*sealWorld).on, func() {
		go func() {
			n, err := w.st.SweepAnnotations(w.ctx)
			if err == nil && n != 1 {
				err = fmt.Errorf("deleted %d entries, want 1", n)
			}
			swept <- err
		}()
		waitForLockWait(t, w.c, swept)
		w.exec(`SET lock_timeout = '1ms'`) // free, or an error at once
		w.exec(`SELECT 1 FROM users FOR UPDATE`)
		w.exec(`RESET lock_timeout`)
	})
	noError(t, "the switch", err)
	noError(t, "the sweep", recvErr(t, swept, "the sweep"))
	w.wantForms("after the sweep", "1:1 2:1 3:1")
}

// shareStore makes mail's message store its group's store, as before the
// stores of accounts.
func (w *sealWorld) shareStore() {
	w.t.Helper()
	w.setBack(`UPDATE customer_groups SET deduplicate = true WHERE id = $1`, w.group())
	w.setBack(`UPDATE message_stores SET account_id = NULL, group_id = $2 WHERE account_id = $1`, w.mail.ID, w.group())
}

// TestRefusedSwitchMakesNoKey: what is refused under the locks makes no
// content key and converts nothing: a switch on by someone who is not the
// owner (any more), of an account that is gone, on its group's store
// without the right to separate it, or on already; the default of an
// unknown group; a rekey with a key that cannot be rewrapped; and a disable
// while a group's default is on, which names that and not a damaged entry.
// Counter-proofs: call newContentKey right after firstContentKey in
// SwitchContentEncryptionAs, and in SetGroupEncryption; create the key
// before the rewraps in RekeyContentKeys; open the entries before
// contentInUse in retireContentKeysUnused.
func TestRefusedSwitchMakesNoKey(t *testing.T) {
	w := newSealWorld(t)
	bob := w.user("bob")
	refused := func(what string, want, err error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
		if got := w.liveKeys(); got != "0" {
			t.Errorf("%s: %s live keys", what, got)
		}
		w.wantForms(what, "1:0 2:0 3:0")
	}
	as := func(account int64, opts store.ContentSwitchOptions) error {
		_, err := w.st.SwitchContentEncryptionAs(w.ctx, account, true, noWrap(t), opts)
		return err
	}
	refused("another owner", store.ErrContentOwnerOnly, as(w.mail.ID, store.ContentSwitchOptions{Owner: bob.ID}))
	refused("an account that is gone", store.ErrNotFound, as(w.mail.ID+100, store.ContentSwitchOptions{Owner: w.alice.ID}))
	_, err := w.st.SetGroupEncryption(w.ctx, w.group()+100, store.GroupEncryptionDefault, true, noWrap(t))
	refused("an unknown group", store.ErrUnknownGroup, err)
	w.setBack(`UPDATE accounts SET content_encryption = 'on' WHERE id = $1`, w.mail.ID)
	refused("on already", store.ErrContentUnchanged, as(w.mail.ID, store.ContentSwitchOptions{}))
	w.setBack(`UPDATE accounts SET content_encryption = 'off' WHERE id = $1`, w.mail.ID)
	w.shareStore()
	refused("on the group's store", store.ErrContentNeedsAdmin, as(w.mail.ID, store.ContentSwitchOptions{Owner: w.alice.ID, NoSeparation: true}))

	w.must(w.groupOn(w.st, wrapUnder(1, w.k1)))
	broken := errors.New("does not open")
	if _, err := w.st.RekeyContentKeys(w.ctx, 2, noWrap(t), func(store.ContentKey) (store.WrappedContentKey, bool, error) {
		return store.WrappedContentKey{}, false, broken
	}); !errors.Is(err, broken) {
		t.Errorf("rekey: %v", err)
	}
	w.st.SetContentKeys(rawKeys(t, w.k1))
	w.damage(1)
	_, err = w.st.RetireContentKeysUnused(w.ctx)
	if _, ok := errors.AsType[*store.ContentInUseError](err); !ok {
		t.Errorf("disable with a group default on: %v", err)
	}
	w.wantForms("after rekey and disable", "1:1 2:1 3:1")
}

// TestContentSwitchAllowed: the check without a lock gives the answers of
// the switch, and waits for none of its locks. Counter-proof: leave a check
// out: its line differs.
func TestContentSwitchAllowed(t *testing.T) {
	w := newSealWorld(t)
	bob := w.user("bob")
	_, own := w.imap(bob, "of bob")
	tx := w.begin()
	defer func() { _ = tx.Rollback(w.ctx) }()
	check := func(what string, account int64, opts store.ContentSwitchOptions, want error) {
		t.Helper()
		err := w.st.ContentSwitchAllowed(w.ctx, account, opts)
		if !errors.Is(err, want) || (err == nil) != (want == nil) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
	}
	if _, err := tx.Exec(w.ctx, `LOCK TABLE content_keys, message_annotations IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	mine := store.ContentSwitchOptions{Owner: w.alice.ID, NoSeparation: true}
	check("allowed", w.mail.ID, mine, nil)
	check("the operator", own.AccountID, store.ContentSwitchOptions{}, nil)
	check("another owner", own.AccountID, mine, store.ErrContentOwnerOnly)
	check("gone", w.mail.ID+100, mine, store.ErrNotFound)
	w.setBack(`UPDATE accounts SET content_encryption = 'enabling' WHERE id = $1`, w.mail.ID)
	check("on already", w.mail.ID, mine, store.ErrContentUnchanged)
	w.setBack(`UPDATE accounts SET content_encryption = 'disabling' WHERE id = $1`, w.mail.ID)
	check("being switched off", w.mail.ID, mine, nil)
	w.shareStore()
	check("on the group's store", w.mail.ID, mine, store.ErrContentNeedsAdmin)
	check("on the group's store, the operator", w.mail.ID, store.ContentSwitchOptions{}, nil)
	w.exec(`UPDATE blob_encryption SET state = 'decrypting', generation = generation + 1`)
	if _, ok := errors.AsType[*store.AtRestNotOnError](w.st.ContentSwitchAllowed(w.ctx, w.mail.ID, mine)); !ok {
		t.Error("encryption at rest is not on, and the switch is allowed")
	}
}

// TestSecondSwitchConvertsNothing: off and on again finds the content key
// and makes none. Counter-proof: call newContentKey on every switch on.
func TestSecondSwitchConvertsNothing(t *testing.T) {
	w := newSealWorld(t)
	w.must(w.on(w.st, wrapUnder(1, w.k1)))
	_, err := w.st.SwitchContentEncryption(w.ctx, w.mail.ID, false, nil)
	w.must(err)
	w.must(w.on(w.st, noWrap(t)))
	w.must(w.groupOn(w.st, noWrap(t)))
	w.wantForms("after all", "1:1 2:1 3:1")
}

// TestRekeySealsAnnotations: a rekey seals every entry under the new key
// and retires the old one, also when no account is encrypted. A damaged
// entry stays as it is and keeps its key. An old key that does not open
// stops the rekey. Counter-proofs: leave convertAnnotations out when old is
// given; leave AnnotationKeyInUse out of retireOldContentKeys.
func TestRekeySealsAnnotations(t *testing.T) {
	t.Run("all", func(t *testing.T) {
		w := newSealWorld(t)
		w.must(w.on(w.st, wrapUnder(1, w.k1)))
		w.st.SetContentKeys(rawKeys(t, w.k1))
		w.must(w.encryptOff())
		w.sealsIn(2)
		if _, err := w.st.RekeyContentKeys(w.ctx, 2, wrapUnder(2, w.k2), func(k store.ContentKey) (store.WrappedContentKey, bool, error) {
			r, _, err := rewrapUnder(2, w.k1)(k)
			r.Key = nil
			return r, true, err
		}); err == nil {
			t.Error("a rekey without the old key")
		}
		w.wantForms("after the refused rekey", "1:1 2:1 3:1")
		r, err := w.st.RekeyContentKeys(w.ctx, 2, wrapUnder(2, w.k2), rewrapUnder(2, w.k1))
		if err != nil || r.Created != 2 || r.Retired != 1 {
			t.Fatalf("rekey: %+v %v", r, err)
		}
		w.wantForms("after the rekey", "1:2 2:2 3:2")
		w.reopen(nil, w.k2)
		if got := w.notes(w.alice.ID); got != "note 1,note 2,note 3" {
			t.Errorf("notes: %q", got)
		}
	})
	t.Run("damaged", func(t *testing.T) {
		w := newSealWorld(t)
		w.must(w.on(w.st, wrapUnder(1, w.k1)))
		w.damage(2)
		r, err := w.st.RekeyContentKeys(w.ctx, 2, wrapUnder(2, w.k2), rewrapUnder(2, w.k1))
		if err != nil || r.Created != 2 || r.Retired != 0 {
			t.Fatalf("rekey: %+v %v", r, err)
		}
		w.wantForms("after the rekey", "1:2 2:1 3:2")
		w.damage(2) // back: its key is still there
		w.st.SetContentKeys(rawKeys(t, w.k1, w.k2))
		if got := w.notes(w.alice.ID); got != "note 1,note 2,note 3" {
			t.Errorf("notes: %q", got)
		}
	})
}

// encryptOff converts mail back to plaintext.
func (w *sealWorld) encryptOff() error { return w.encrypt(w.mail.ID, false) }

// sealsIn sets how many entries a conversion and verify read at a time.
func (w *sealWorld) sealsIn(rows int32) { w.t.Cleanup(store.SetAnnotationFormRows(rows)) }

// reopen gives the store the content keys by ID; a nil one is not there.
func (w *sealWorld) reopen(keys ...[]byte) {
	w.t.Helper()
	k := contentcrypt.NewKeys()
	for i, b := range keys {
		if b != nil {
			w.must(k.Add(uint16(i+1), b)) //nolint:gosec // small
		}
	}
	w.st.SetContentKeys(k)
}

// TestDisableOpensAnnotations: the retirement of the content keys opens
// every entry, tags in their order. One that stops in the middle, here at a
// damaged entry, which it names, changes nothing and can be repeated.
// Counter-proofs: retire the keys before the entries are opened and in a
// transaction of its own; leave convertAnnotations out: the entries keep
// their sealed form.
func TestDisableOpensAnnotations(t *testing.T) {
	w := newSealWorld(t)
	w.change(w.alice.ID, store.AnnotationChange{SHA256: annotationSHA(4), AddTags: []string{"b", `"a", {x}`, "ä"}})
	before := w.str(`SELECT string_agg(sha256 || version || coalesce(note_version::text, '') || size || tags::text || coalesce(note, '-') || changed_at, ',' ORDER BY sha256) FROM message_annotations`)
	w.must(w.on(w.st, wrapUnder(1, w.k1)))
	w.st.SetContentKeys(rawKeys(t, w.k1))
	w.must(w.encryptOff())
	w.sealsIn(1)
	w.damage(3)
	_, err := w.st.RetireContentKeysUnused(w.ctx)
	damaged, ok := errors.AsType[*store.AnnotationDamagedError](err)
	if !ok || damaged.UserID != w.alice.ID || damaged.SHA256 != annotationSHA(3) ||
		!strings.Contains(err.Error(), fmt.Sprintf("user %d ", w.alice.ID)) || !strings.Contains(err.Error(), annotationSHA(3)) {
		t.Errorf("with a damaged entry: %v", err)
	}
	if got := w.liveKeys(); got != "1" {
		t.Errorf("%s live keys", got)
	}
	w.wantForms("after the refusal", "1:1 2:1 3:1 4:1")
	w.damage(3) // back
	if n, err := w.st.RetireContentKeysUnused(w.ctx); err != nil || n != 1 {
		t.Fatalf("disable: %d %v", n, err)
	}
	if after := w.str(`SELECT string_agg(sha256 || version || coalesce(note_version::text, '') || size || tags::text || coalesce(note, '-') || changed_at, ',' ORDER BY sha256) FROM message_annotations`); after != before {
		t.Errorf("after disable:\n%s\nbefore:\n%s", after, before)
	}
}

// TestSealingKeepsVersions: sealing, resealing and opening change neither
// version nor time and write nothing to the change log. Counter-proof: set
// version = gen_random_uuid() in SealAnnotations.
func TestSealingKeepsVersions(t *testing.T) {
	w := newSealWorld(t)
	const state = `SELECT (SELECT count(*) FROM offline_changes WHERE kind = 4) || string_agg(version::text || note_version || size || changed_at, ',' ORDER BY sha256) FROM message_annotations`
	before := w.str(state)
	w.must(w.on(w.st, wrapUnder(1, w.k1)))
	w.st.SetContentKeys(rawKeys(t, w.k1))
	if got := w.str(state); got != before {
		t.Errorf("sealed: %s\nbefore: %s", got, before)
	}
	w.must(w.encryptOff())
	_, err := w.st.RekeyContentKeys(w.ctx, 2, wrapUnder(2, w.k2), rewrapUnder(2, w.k1))
	w.must(err)
	w.reopen(nil, w.k2)
	_, err = w.st.RetireContentKeysUnused(w.ctx)
	w.must(err)
	w.wantForms("opened", "1:0 2:0 3:0")
	if got := w.str(state); got != before {
		t.Errorf("opened: %s\nbefore: %s", got, before)
	}
}

// TestDamagedAnnotation: a damaged entry, or one moved from another user,
// is named by a read and a write, which leaves it as it is; the others go
// on. Counter-proof: leave the damaged rows out of Unreadable.
func TestDamagedAnnotation(t *testing.T) {
	w := newSealWorld(t)
	w.must(w.on(w.st, wrapUnder(1, w.k1)))
	bob := w.user("bob")
	_, err := w.st.ShareAccount(w.ctx, w.account(w.mail.ID).Ref(), bob.ID)
	w.must(err)
	w.exec(`INSERT INTO message_annotations (user_id, sha256, version, note_version, size, crypt_version, crypt_key_id, sealed)
		SELECT $1, sha256, version, note_version, size, 1, 1, sealed FROM message_annotations WHERE sha256 = $2`, bob.ID, annotationSHA(1))
	w.damage(2)
	for user, want := range map[int64]string{w.alice.ID: "note 1,note 3|" + annotationSHA(2), bob.ID: "|" + annotationSHA(1)} {
		page, _, err := w.st.AnnotationPage(w.ctx, user, "")
		w.must(err)
		if got := w.notes(user) + "|" + strings.Join(page.Unreadable, ","); got != want {
			t.Errorf("user %d reads %q, want %q", user, got, want)
		}
	}
	r := w.change(w.alice.ID, store.AnnotationChange{SHA256: annotationSHA(2), AddTags: []string{"x"}}, store.AnnotationChange{SHA256: annotationSHA(3), AddTags: []string{"x"}})
	if r[0].Result != store.AnnotationUnreadable || r[0].Current != nil || r[1].Result != store.AnnotationDone {
		t.Errorf("a write: %+v", r)
	}
	w.damage(2) // back
	if got := w.notes(w.alice.ID); got != "note 1,note 2,note 3" {
		t.Errorf("the damaged entry changed: %q", got)
	}
}

// TestCheckContentAnnotations: verify names a damaged entry, one in
// plaintext beside a live key and one under a key that is not live, each
// with its user, and nothing without a content key. Counter-proof: leave
// c.annotations out of CheckContent.
func TestCheckContentAnnotations(t *testing.T) {
	w := newSealWorld(t)
	w.sealsIn(2)
	check := func(want string) {
		t.Helper()
		var got []string
		w.must(w.st.CheckContent(w.ctx, func(f store.ContentFinding) {
			if f.Table == "message_annotations" && f.UserID == w.alice.ID && f.Store == 0 {
				got = append(got, strings.TrimLeft(f.SHA256[59:], "0")+" "+f.Kind)
			}
		}))
		if g := strings.Join(got, ", "); g != want {
			t.Errorf("findings %q, want %q", g, want)
		}
	}
	check("")
	w.must(w.on(w.st, wrapUnder(1, w.k1)))
	w.st.SetContentKeys(rawKeys(t, w.k1))
	check("")
	w.damage(1)
	w.setBack(`UPDATE message_annotations SET crypt_version = 0, crypt_key_id = NULL, sealed = NULL, tags = '{x}', note = 'y' WHERE sha256 = $1`, annotationSHA(2))
	w.setBack(`ALTER TABLE message_annotations DROP CONSTRAINT IF EXISTS message_annotations_crypt_key_id_fkey`)
	w.setBack(`UPDATE message_annotations SET crypt_key_id = 7, sealed = set_byte(sealed, 2, 7) WHERE sha256 = $1`, annotationSHA(3))
	check(fmt.Sprintf("1 %s, 2 %s, 3 %s", store.ContentUnreadable, store.ContentPlaintext, store.ContentKeyGone))
}

// TestContentKeyPlace: one has the place, another waits and is counted, and
// a wait that is given up takes nothing. Counter-proof: a second place.
func TestContentKeyPlace(t *testing.T) {
	st := storetest.New(t)
	release, err := st.ContentKeyPlace(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := st.ContentKeyPlace(ctx)
		done <- err
	}()
	for end := time.Now().Add(testwait.Limit(t)); st.ContentKeyWaiters() != 1; {
		select {
		case err := <-done:
			t.Fatalf("a second one got the place: %v", err)
		default:
		}
		if time.Now().After(end) {
			t.Fatal("nobody waits")
		}
	}
	cancel()
	if err := recvErr(t, done, "the one that gave up"); !errors.Is(err, context.Canceled) {
		t.Errorf("given up: %v", err)
	}
	release()
	again, err := st.ContentKeyPlace(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	again()
}
