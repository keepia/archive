package store_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// Users' own tags and notes (pklnx/archivum#269, part 1).

func annotationSHA(n int) string { return offlineMeta(n).SHA256 }

// change applies changes for a user.
func (w *offlineWorld) change(user int64, changes ...store.AnnotationChange) []store.AnnotationResult {
	w.t.Helper()
	r, err := w.st.ChangeAnnotations(w.ctx, user, changes)
	w.must(err)
	return r
}

// note gives message n a tag and a note of a user without an entry on it.
func (w *offlineWorld) note(user int64, n int, text string) store.Annotation {
	w.t.Helper()
	r := w.change(user, store.AnnotationChange{SHA256: annotationSHA(n), AddTags: []string{"tag"}, Note: &store.NoteChange{Text: text}})[0]
	if r.Result != store.AnnotationDone || r.Note != store.NoteOK || r.Current == nil {
		w.t.Fatalf("a note on message %d: %+v", n, r)
	}
	return *r.Current
}

// notes are the user's notes the store returns for messages 1 to 9.
func (w *offlineWorld) notes(user int64) string {
	w.t.Helper()
	var shas []string
	for n := range 9 {
		shas = append(shas, annotationSHA(n+1))
	}
	as, err := w.st.Annotations(w.ctx, user, shas)
	w.must(err)
	var out []string
	for _, a := range as.Entries {
		out = append(out, a.Note)
	}
	return strings.Join(out, ",")
}

// entries are the user's rows, visible or not.
func (w *offlineWorld) entries(user int64) string {
	w.t.Helper()
	return w.str(`SELECT count(*) FROM message_annotations WHERE user_id = $1`, user)
}

func (w *offlineWorld) sweep(want int64) {
	w.t.Helper()
	n, err := w.st.SweepAnnotations(w.ctx)
	w.must(err)
	if n != want {
		w.t.Fatalf("the sweep deleted %d entries, want %d", n, want)
	}
}

// TestAnnotationMigration: 00061 goes down and up with entries, their
// entries in the change log and API keys with annotate. Down keeps the rest
// of the log and of a key's scopes, and restores the old checks.
// Counter-proof: leave out the deletion of the kind-4 entries in Down: the
// old check refuses them, and Down fails.
func TestAnnotationMigration(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	w.note(alice.ID, 1, "one")
	insertKey := func(name, scopes string) error {
		_, err := w.c.Exec(w.ctx, `INSERT INTO api_keys (user_id, key_hash, hint, name, scopes) VALUES ($1, $2, 'abcd', $3, $4::text[])`,
			alice.ID, randomHash(t), name, scopes)
		return err
	}
	w.must(insertKey("own", "{annotate}"))
	w.must(insertKey("both", "{read,annotate}"))
	w.must(insertKey("read", "{read}"))
	if err := insertKey("mixed", "{annotate,metrics}"); err == nil {
		t.Fatal("metrics is not alone in its key")
	}
	const kinds = `SELECT string_agg(DISTINCT kind::text, ',') FROM offline_changes`
	if got := w.str(kinds); got != "1,4" {
		t.Fatalf("kinds %s before Down", got)
	}
	others := w.str(`SELECT count(*) FROM offline_changes WHERE kind <> 4`)

	storetest.DownAbove(t, w.st, 61)
	if m, err := w.st.MigrateDown(w.ctx); err != nil || !strings.Contains(m, "00061_message_annotations") {
		t.Fatalf("down: %q %v", m, err)
	}
	if got := w.str(`SELECT string_agg(name || scopes::text, ' ' ORDER BY name) FROM api_keys`); got != "both{read} read{read}" {
		t.Errorf("keys after Down: %s", got)
	}
	if got := w.str(`SELECT count(*) FROM offline_changes`); got != others {
		t.Errorf("%s log entries after Down, want %s", got, others)
	}
	if got := w.str(`SELECT count(*) FROM (SELECT proname FROM pg_proc WHERE proname LIKE '%annotation%'
		UNION ALL SELECT relname FROM pg_class WHERE relname LIKE '%annotation%' OR relname = 'offline_changes_user_idx'
		UNION ALL SELECT attname FROM pg_attribute WHERE attrelid = 'offline_changes'::regclass AND attname = 'user_id') x`); got != "0" {
		t.Errorf("Down left %s objects", got)
	}
	if err := insertKey("late", "{annotate}"); err == nil {
		t.Error("the old check accepted annotate")
	}
	if _, err := w.c.Exec(w.ctx, `INSERT INTO offline_changes (kind, sha256) VALUES (4, $1)`, annotationSHA(1)); err == nil {
		t.Error("the old check accepted kind 4")
	}

	if _, err := w.st.Migrate(w.ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
	w.must(insertKey("late", "{annotate}"))
	w.note(alice.ID, 1, "again")
	if got := w.notes(alice.ID); got != "again" {
		t.Errorf("notes after Up: %q", got)
	}
}

// TestAnnotationForm: the table takes exactly one form of an entry, and
// none without content. Counter-proof: drop message_annotations_form_check
// from the migration.
func TestAnnotationForm(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	for _, x := range []struct {
		name, columns, values string
		ok                    bool
	}{
		{"tags", "tags", "'{a}'", true},
		{"note", "tags, note, note_version", "'{}', 'n', gen_random_uuid()", true},
		{"sealed", "crypt_version, crypt_key_id, sealed", "1, 1, 'x'", true},
		{"nothing", "tags", "'{}'", false},
		{"no tags array", "note, note_version", "'n', gen_random_uuid()", false},
		{"empty note", "tags, note, note_version", "'{a}', '', gen_random_uuid()", false},
		{"note without version", "tags, note", "'{}', 'n'", false},
		{"version without note", "tags, note_version", "'{a}', gen_random_uuid()", false},
		{"sealed without key", "crypt_version, sealed", "1, 'x'", false},
		{"sealed and tags", "crypt_version, crypt_key_id, sealed, tags", "1, 1, 'x', '{a}'", false},
		{"plaintext and sealed", "sealed, tags", "'x', '{a}'", false},
		{"unknown form", "crypt_version, tags", "2, '{a}'", false},
	} {
		_, err := w.c.Exec(w.ctx, `INSERT INTO message_annotations (user_id, sha256, version, size, `+x.columns+`)
			VALUES ($1, $2, gen_random_uuid(), 1, `+x.values+`)`, alice.ID, namedHash(x.name))
		if (err == nil) != x.ok {
			t.Errorf("%s: %v", x.name, err)
		}
	}
}

// TestAnnotationsOnlyAuthor: two users who see the same message each have
// an entry of their own on it, and neither reads the other's; a third
// without the message gets nothing and can write nothing, as for a message
// that does not exist. Counter-proof: drop user_id from AnnotationsOf.
func TestAnnotationsOnlyAuthor(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob, carol := w.user("alice"), w.user("bob"), w.user("carol")
	mail, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	_, err := w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID)
	w.must(err)
	w.note(alice.ID, 1, "of alice")
	w.note(bob.ID, 1, "of bob")
	for user, want := range map[int64]string{alice.ID: "of alice", bob.ID: "of bob", carol.ID: ""} {
		if got := w.notes(user); got != want {
			t.Errorf("user %d reads %q, want %q", user, got, want)
		}
		page, next, err := w.st.AnnotationPage(w.ctx, user, "")
		w.must(err)
		if next != "" || len(page.Unreadable) != 0 || len(page.Entries) != len(strings.Fields(want))/2 || len(page.Entries) == 1 && page.Entries[0].Note != want {
			t.Errorf("user %d walks %+v, want %q", user, page, want)
		}
	}
	for i, r := range w.change(carol.ID,
		store.AnnotationChange{SHA256: annotationSHA(1), AddTags: []string{"x"}, Note: &store.NoteChange{Text: "y"}},
		store.AnnotationChange{SHA256: annotationSHA(2), AddTags: []string{"x"}, Note: &store.NoteChange{Text: "y"}}) {
		if r.Result != store.AnnotationNotFound || r.Note != "" || r.Current != nil || r.TagsNotAdded != nil || r.Limits != nil {
			t.Errorf("a message carol does not see, change %d: %+v", i, r)
		}
	}
	if got := w.entries(carol.ID); got != "0" {
		t.Errorf("carol has %s entries", got)
	}
}

// TestAnnotationsEndOfAccess: when the user's last visible location goes,
// whatever the cause, the entry is served to nobody at once and gone after
// the sweep; a write is not_found meanwhile. Counter-proofs: leave the
// scope predicate and the folder list out of VisibleHashes: the four cases
// in which the mail stays in the archive still read the note; take every
// hash asked for as visible in visibleIn: all six do; read an OwnerScope
// there: the entries on shared mail and mail seen by address cannot be
// written.
func TestAnnotationsEndOfAccess(t *testing.T) {
	type world struct {
		*offlineWorld
		alice, bob *store.User
		mail, jour *store.Account
	}
	for _, x := range []struct {
		name   string
		author func(w *world) int64
		n      int // the message with the note
		end    func(w *world)
	}{
		{"unshare", func(w *world) int64 { return w.bob.ID }, 1, func(w *world) {
			w.must(w.st.UnshareAccount(w.ctx, w.account(w.mail.ID).Ref(), w.bob.ID))
		}},
		{"group change of the reader", func(w *world) int64 { return w.bob.ID }, 1, func(w *world) {
			g, err := w.st.CreateGroupWith(w.ctx, "other", false)
			w.must(err)
			_, err = w.st.SetUserGroup(w.ctx, w.bob.ID, g.ID)
			w.must(err)
		}},
		{"end of access by address", func(w *world) int64 { return w.bob.ID }, 2, func(w *world) {
			var id int64
			w.must(w.c.QueryRow(w.ctx, `SELECT id FROM address_access WHERE user_id = $1`, w.bob.ID).Scan(&id))
			_, err := w.st.RemoveAddressAccess(w.ctx, id, nil, "operator")
			w.must(err)
		}},
		{"account move", func(w *world) int64 { return w.alice.ID }, 1, func(w *world) {
			w.must(w.st.UnshareAccount(w.ctx, w.account(w.mail.ID).Ref(), w.bob.ID))
			w.must(w.st.SetAccountOwner(w.ctx, w.account(w.mail.ID).Ref(), w.bob.ID, false))
		}},
		{"retention", func(w *world) int64 { return w.alice.ID }, 2, func(w *world) {
			_, err := w.st.AddRetentionRule(w.ctx, store.NewRetentionRule{AccountID: w.jour.ID, Years: 1})
			w.must(err)
			if n, err := w.retention(); err != nil || n != 1 {
				w.t.Fatalf("retention deleted %d: %v", n, err)
			}
		}},
		{"purge", func(w *world) int64 { return w.alice.ID }, 1, func(w *world) { w.must(w.purge(w.mail.ID)) }},
	} {
		t.Run(x.name, func(t *testing.T) {
			w := &world{offlineWorld: newOfflineWorld(t)}
			w.alice, w.bob = w.user("alice"), w.user("bob")
			var inbox *store.Folder
			w.mail, inbox = w.imap(w.alice, "mail")
			w.jour = w.journal(w.alice, "journal")
			w.save(inbox, 1)
			_, err := w.receive(w.jour.ID, 2, "bob@example.com")
			w.must(err)
			_, err = w.st.ShareAccount(w.ctx, w.account(w.mail.ID).Ref(), w.bob.ID)
			w.must(err)
			_, err = w.st.AddAddressAccess(w.ctx, w.account(w.jour.ID).Ref(), w.bob.ID, "bob@example.com", "2000-01-01", "")
			w.must(err)
			author := x.author(w)
			w.note(author, x.n, "mine")
			w.sweep(0)
			if got := w.notes(author); got != "mine" {
				t.Fatalf("before the end: %q", got)
			}
			x.end(w)
			if got := w.notes(author); got != "" {
				t.Errorf("still served: %q", got)
			}
			if page, _, err := w.st.AnnotationPage(w.ctx, author, ""); err != nil || len(page.Entries) != 0 {
				t.Errorf("the walk still has %+v, %v", page, err)
			}
			if r := w.change(author, store.AnnotationChange{SHA256: annotationSHA(x.n), RemoveTags: []string{"tag"}})[0]; r.Result != store.AnnotationNotFound {
				t.Errorf("a write: %+v", r)
			}
			if got := w.entries(author); got != "1" {
				t.Fatalf("%s rows before the sweep", got)
			}
			w.sweep(1)
			if got := w.entries(author); got != "0" {
				t.Errorf("%s rows after the sweep", got)
			}
		})
	}
}

// TestAnnotationsStayWhileVisible: an entry stays while one location is
// left that the user sees: in another own account, or only through a share;
// in a removed account whose mail is kept; and while the user is locked.
// Counter-proof: sweep a hash as soon as one of its locations is not
// visible (VisibleHashes without the hashes that have another location).
func TestAnnotationsStayWhileVisible(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	own, ownBox := w.imap(bob, "own")
	_, second := w.imap(bob, "second")
	w.save(inbox, 1)
	w.save(ownBox, 1)
	w.save(ownBox, 2)
	w.save(second, 2)
	w.save(second, 3)
	_, err := w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID)
	w.must(err)
	for n, text := range []string{"one", "two", "three"} {
		w.note(bob.ID, n+1, text)
	}
	kept := func(what string) {
		t.Helper()
		w.sweep(0)
		if got := w.notes(bob.ID); got != "one,two,three" {
			t.Fatalf("%s: %q", what, got)
		}
	}
	// Locations of others that bob does not see do not matter either way.
	_, hidden := w.imap(alice, "hidden")
	w.save(hidden, 3)
	kept("with a location bob does not see")
	_, err = w.st.DeleteOrRemoveAccount(w.ctx, w.account(own.ID).Ref())
	w.must(err)
	kept("account removed, mail kept")
	w.must(w.purge(own.ID)) // message 1 is left in the share, 2 in the other account
	kept("purged")
	w.must(w.st.SetUserLocked(w.ctx, bob.ID, true))
	kept("user locked")
}

// TestSweepSparesChanged: the sweep reads an entry the user does not see,
// the user gets access again and changes it, and the sweep then deletes
// only the entry that has not changed. Counter-proof: drop the version from
// the query SweepAnnotations.
func TestSweepSparesChanged(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	w.save(inbox, 2)
	share := func() {
		t.Helper()
		_, err := w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID)
		w.must(err)
	}
	share()
	was := w.note(bob.ID, 1, "one")
	w.note(bob.ID, 2, "two")
	w.must(w.st.UnshareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID))

	f := newLockFixtureOn(t, w.st, w.url)
	var n int64
	f.whilePaused(at("KeyShareUser", 0, bob.ID), func() (err error) {
		n, err = f.traced.SweepAnnotations(w.ctx)
		return err
	}, func() {
		share()
		r := w.change(bob.ID, store.AnnotationChange{SHA256: was.SHA256, Note: &store.NoteChange{Text: "new", Base: was.NoteVersion}})[0]
		if r.Note != store.NoteOK {
			t.Fatalf("the change: %+v", r)
		}
	})
	if got := w.notes(bob.ID); n != 1 || got != "new" {
		t.Errorf("the sweep deleted %d entries and left %q, want 1 and \"new\"", n, got)
	}
}

// whilePaused runs call, which pauses by rule, and meanwhile do.
func (f *lockFixture) whilePaused(rule pauseRule, call func() error, do func()) {
	f.t.Helper()
	f.mu.Lock()
	f.rule = &rule
	f.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case <-f.held:
	case err := <-done:
		f.t.Fatalf("ended before its pause point: %v", err)
	case <-time.After(testwait.Limit(f.t)):
		f.t.Fatal("waiting for the pause point")
	}
	do()
	f.open()
	noError(f.t, "the paused call", recvErr(f.t, done, "the paused call"))
}

// TestAnnotationsSwitchBetweenReads: bob sees a journal message by address.
// Between the reading of his scope and of the locations the account's
// content encryption is switched on and its envelopes are sealed. The sweep
// keeps his note, and a write is done. Counter-proof: read the scope
// outside the snapshot in visibleIn: the scope then has the plain address,
// the locations only the sealed one.
func TestAnnotationsSwitchBetweenReads(t *testing.T) {
	afterScope := pauseRule{match: func(sql string, _ []any) bool { return strings.Contains(sql, "-- name: LiveContentKeys ") }}
	for _, op := range []string{"sweep", "write"} {
		t.Run(op, func(t *testing.T) {
			w := newOfflineWorld(t)
			w.allowEncryption()
			keys := storetest.ContentKeys(t)
			w.st.SetContentKeys(keys)
			alice, bob := w.user("alice"), w.user("bob")
			jour := w.journal(alice, "journal")
			_, err := w.receive(jour.ID, 1, "bob@example.com")
			w.must(err)
			_, err = w.st.AddAddressAccess(w.ctx, w.account(jour.ID).Ref(), bob.ID, "bob@example.com", "2000-01-01", "")
			w.must(err)
			w.note(bob.ID, 1, "seen by address")

			f := newLockFixtureOn(t, w.st, w.url)
			f.traced.SetContentKeys(keys)
			f.whilePaused(afterScope, func() error {
				if op == "sweep" {
					n, err := f.traced.SweepAnnotations(w.ctx)
					if n != 0 {
						t.Errorf("the sweep deleted %d entries", n)
					}
					return err
				}
				r, err := f.traced.ChangeAnnotations(w.ctx, bob.ID, []store.AnnotationChange{{SHA256: annotationSHA(1), AddTags: []string{"new"}}})
				if err == nil && r[0].Result != store.AnnotationDone {
					t.Errorf("the write: %+v", r[0])
				}
				return err
			}, func() {
				w.must(w.encrypt(jour.ID, true))
				if got := w.str(`SELECT count(*) FROM envelopes WHERE crypt_version = 1`); got != "1" {
					t.Fatalf("%s sealed envelopes", got)
				}
			})
			w.sweep(0)
			if got := w.notes(bob.ID); got != "seen by address" {
				t.Errorf("bob's note: %q", got)
			}
		})
	}
}

// TestSweepSkipsUser: a user whose scope cannot be computed, or every user
// while a live content key is not open, keeps the entries, and reads and
// writes fail instead of finding less. The others are swept. A key the
// loader can open is loaded. Counter-proofs: go on with an empty scope when
// addressParamsWith fails; leave the check of the live keys out of
// visibleIn; leave keysWith out of visibleSnapshot.
func TestSweepSkipsUser(t *testing.T) {
	setup := func(t *testing.T) (w *offlineWorld, bob, carol int64, jour *store.Account) {
		w = newOfflineWorld(t)
		alice, b, c := w.user("alice"), w.user("bob"), w.user("carol")
		jour = w.journal(alice, "journal")
		_, box := w.imap(c, "carols")
		_, err := w.receive(jour.ID, 1, "bob@example.com")
		w.must(err)
		w.save(box, 2)
		_, err = w.st.AddAddressAccess(w.ctx, w.account(jour.ID).Ref(), b.ID, "bob@example.com", "2000-01-01", "")
		w.must(err)
		w.note(b.ID, 1, "of bob")
		w.note(c.ID, 2, "of carol")
		// An entry of each on a message nobody has.
		w.exec(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) SELECT u, $2, gen_random_uuid(), 1, '{x}' FROM unnest($1::bigint[]) u`,
			[]int64{b.ID, c.ID}, annotationSHA(9))
		return w, b.ID, c.ID, jour
	}
	refused := func(w *offlineWorld, user int64) {
		w.t.Helper()
		if _, err := w.st.Annotations(w.ctx, user, []string{annotationSHA(1)}); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
			w.t.Errorf("a read: %v", err)
		}
		if _, err := w.st.ChangeAnnotations(w.ctx, user, []store.AnnotationChange{{SHA256: annotationSHA(1), RemoveTags: []string{"tag"}}}); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
			w.t.Errorf("a write: %v", err)
		}
	}
	t.Run("scope", func(t *testing.T) {
		w, bob, carol, jour := setup(t)
		// Encrypted, and no key anywhere: bob's address has no tag.
		w.setBack(`UPDATE accounts SET content_encryption = 'on' WHERE id = $1`, jour.ID)
		n, err := w.st.SweepAnnotations(w.ctx)
		if n != 1 || !errors.Is(err, contentcrypt.ErrKeysNotOpen) || !strings.Contains(err.Error(), fmt.Sprintf("user %d:", bob)) {
			t.Errorf("the sweep: %d %v", n, err)
		}
		if b, c := w.entries(bob), w.entries(carol); b != "2" || c != "1" {
			t.Errorf("bob has %s entries, carol %s, want 2 and 1", b, c)
		}
		refused(w, bob)
	})
	t.Run("live key", func(t *testing.T) {
		w, bob, carol, _ := setup(t)
		w.exec(`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, $1)`, make([]byte, 60))
		if n, err := w.st.SweepAnnotations(w.ctx); n != 0 || !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
			t.Errorf("the sweep: %d %v", n, err)
		}
		if b, c := w.entries(bob), w.entries(carol); b != "2" || c != "2" {
			t.Errorf("bob has %s entries, carol %s, want 2 and 2", b, c)
		}
		refused(w, bob)
		loads := 0
		w.st.SetContentKeyLoader(func(context.Context) (*contentcrypt.Keys, error) {
			loads++
			return storetest.ContentKeys(t), nil
		})
		w.sweep(2)
		if got := w.notes(bob); got != "of bob" || loads != 1 {
			t.Errorf("with the key loaded %d times: %q", loads, got)
		}
	})
}

// TestDeletionsIgnoreAnnotations: while a transaction holds an entry, the
// account's removal, its purge, a retention run and a legal hold on the
// message all finish. Counter-proof: a foreign key to messages with ON
// DELETE CASCADE in the migration (over a unique index on the hash): the
// purge and the run wait until the lock timeout.
func TestDeletionsIgnoreAnnotations(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	jour := w.journal(alice, "journal")
	w.save(inbox, 1)
	_, err := w.receive(jour.ID, 2, "a@example.com")
	w.must(err)
	w.note(alice.ID, 1, "one")
	w.note(alice.ID, 2, "two")

	// Every wait for a lock now fails, instead of hanging the test.
	st, err := store.Open(w.ctx, w.url, store.WithSessionSettings(`SET lock_timeout = '5s'`))
	w.must(err)
	defer st.Close()
	all := w.st
	w.st = st
	tx := w.begin()
	if tag, err := tx.Exec(w.ctx, `UPDATE message_annotations SET changed_at = now()`); err != nil || tag.RowsAffected() != 2 {
		t.Fatalf("held %v: %v", tag, err)
	}
	hold, err := st.AddLegalHold(w.ctx, store.NewLegalHold{Name: "h", AccountID: &jour.ID})
	if err != nil {
		t.Errorf("a hold: %v", err)
	}
	if _, err := st.AddRetentionRule(w.ctx, store.NewRetentionRule{AccountID: jour.ID, Years: 1}); err != nil {
		t.Errorf("a rule: %v", err)
	}
	if err := st.ReleaseLegalHold(w.ctx, hold, nil, "done"); err != nil {
		t.Errorf("its release: %v", err)
	}
	if n, err := w.retention(); err != nil || n != 1 {
		t.Errorf("retention deleted %d: %v", n, err)
	}
	if err := w.purge(mail.ID); err != nil {
		t.Errorf("purge: %v", err)
	}
	w.must(tx.Commit(w.ctx))
	w.st = all
	if got := w.str(`SELECT count(*) FROM messages`); got != "0" {
		t.Errorf("%s messages left", got)
	}
	w.sweep(2)
}

// TestAnnotationConflictRule is section 5 of the plan as far as the server
// decides it: tags in the order of arrival, and compare and set of the note.
// Counter-proof: write the note without comparing Base.
func TestAnnotationConflictRule(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	n := 0
	// fresh is a message without an entry; the functions change its note
	// and its tags.
	fresh := func() (set func(text string, base pgtype.UUID) store.AnnotationResult, tags func(add, remove []string) store.AnnotationResult) {
		n++
		w.save(inbox, n)
		sha := annotationSHA(n)
		return func(text string, base pgtype.UUID) store.AnnotationResult {
				t.Helper()
				return w.change(alice.ID, store.AnnotationChange{SHA256: sha, Note: &store.NoteChange{Text: text, Base: base}})[0]
			}, func(add, remove []string) store.AnnotationResult {
				t.Helper()
				return w.change(alice.ID, store.AnnotationChange{SHA256: sha, AddTags: add, RemoveTags: remove})[0]
			}
	}
	var none pgtype.UUID
	want := func(what string, r store.AnnotationResult, note, current string) store.Annotation {
		t.Helper()
		got := store.Annotation{}
		if r.Current != nil {
			got = *r.Current
		}
		if r.Result != store.AnnotationDone || r.Note != note || got.Note != current || (r.Current == nil) != (current == "" && len(got.Tags) == 0) ||
			got.NoteVersion.Valid != (current != "") || r.Limits != nil {
			t.Fatalf("%s: %+v with %+v, want %s and %q", what, r, got, note, current)
		}
		return got
	}

	t.Run("note", func(t *testing.T) {
		set, tags := fresh()
		one := want("a first note", set("one", none), store.NoteOK, "one")
		same := want("the same text, another base", set("one", none), store.NoteOK, "one")
		if same.Version != one.Version || same.NoteVersion != one.NoteVersion || !same.ChangedAt.Equal(one.ChangedAt) {
			t.Error("the same text gave a new version")
		}
		two := want("on the present version", set("two", one.NoteVersion), store.NoteOK, "two")
		if two.NoteVersion == one.NoteVersion || two.Version == one.Version {
			t.Error("a new text kept a version")
		}
		want("on an old version", set("three", one.NoteVersion), store.NoteConflict, "two")
		want("as if there were none", set("three", none), store.NoteConflict, "two")
		want("a deletion against a changed text", set("", one.NoteVersion), store.NoteConflict, "two")
		if r := tags([]string{"a"}, nil); r.Current.NoteVersion != two.NoteVersion || r.Current.Version == two.Version {
			t.Error("a tag must change the entry's version and not the note's")
		}
		tags(nil, []string{"a"})
		want("a deletion on the present version", set("", two.NoteVersion), store.NoteOK, "")
		want("a second deletion", set("", two.NoteVersion), store.NoteOK, "")
		want("a changed text against a deletion", set("two and more", two.NoteVersion), store.NoteConflict, "")
		want("sent again without a base", set("two and more", none), store.NoteOK, "two and more")
	})
	t.Run("two devices", func(t *testing.T) {
		for _, x := range []struct{ before, first, second string }{
			{"", "not paid yet", "paid"},
			{"Invoice open", "Invoice open, unpaid", "paid"},
			{"", "a\n\npaid", "paid"},
		} {
			set, _ := fresh()
			base := none
			if x.before != "" {
				base = want("before", set(x.before, none), store.NoteOK, x.before).NoteVersion
			}
			want("first", set(x.first, base), store.NoteOK, x.first)
			// The answer has what the device needs to join the texts.
			present := want("second", set(x.second, base), store.NoteConflict, x.first)
			joined := x.first + "\n\n" + x.second
			want("joined", set(joined, present.NoteVersion), store.NoteOK, joined)
			want("joined again after a lost answer", set(joined, present.NoteVersion), store.NoteOK, joined)
		}
	})
	t.Run("the stored form", func(t *testing.T) {
		set, _ := fresh()
		a := want("line ends and white space", set("\u00a0\r\npaid\r\non\rMonday \t\u2003", none), store.NoteOK, "paid\non\nMonday")
		want("white space alone is a deletion", set(" \r\n\u3000", a.NoteVersion), store.NoteOK, "")
	})
	t.Run("tags", func(t *testing.T) {
		_, tags := fresh()
		for _, x := range []struct {
			add, remove []string
			want        string
		}{
			{[]string{"b", "a", "b"}, nil, "b,a"},
			{[]string{"A"}, []string{"b"}, "a,A"}, // different tags never collide
			{[]string{"a"}, []string{"b"}, "a,A"}, // nothing to do
			{nil, []string{"a"}, "A"},             // the same tag: the last to arrive counts
			{[]string{"a"}, nil, "A,a"},
			{nil, []string{"a", "A"}, ""},
		} {
			r := tags(x.add, x.remove)
			got := ""
			if r.Current != nil {
				got = strings.Join(r.Current.Tags, ",")
			}
			if got != x.want || r.Note != "" || r.TagsNotAdded != nil || (r.Current == nil) != (x.want == "") {
				t.Fatalf("+%v -%v: %+v, tags %q, want %q", x.add, x.remove, r, got, x.want)
			}
		}
		if got := w.str(`SELECT count(*) FROM message_annotations WHERE sha256 = $1`, annotationSHA(n)); got != "0" {
			t.Errorf("%s rows of an entry without tags and note", got)
		}
	})
}

// TestAnnotationSameBase: two writers with the same base. While the first
// has read the note and not written it, the second is told that another
// change is running, and then gets the conflict. Counter-proof: leave out
// the user's turn and FOR UPDATE in LockAnnotations: both are ok, and the
// second text is lost.
func TestAnnotationSameBase(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	base := w.note(alice.ID, 1, "start").NoteVersion
	change := func(text string) []store.AnnotationChange {
		return []store.AnnotationChange{{SHA256: annotationSHA(1), Note: &store.NoteChange{Text: text, Base: base}}}
	}
	f := newLockFixtureOn(t, w.st, w.url)
	f.whilePaused(at("SaveAnnotation", 0, alice.ID), func() error {
		r, err := f.traced.ChangeAnnotations(w.ctx, alice.ID, change("first"))
		if err == nil && r[0].Note != store.NoteOK {
			t.Errorf("the first writer: %+v", r[0])
		}
		return err
	}, func() {
		if r, err := w.st.ChangeAnnotations(w.ctx, alice.ID, change("second")); !errors.Is(err, store.ErrAnnotationsBusy) {
			t.Errorf("the second writer meanwhile: %+v %v, want ErrAnnotationsBusy", r, err)
		}
	})
	if r := w.change(alice.ID, change("second")...)[0]; r.Note != store.NoteConflict || r.Current.Note != "first" {
		t.Errorf("the second writer: %+v, current %+v", r, r.Current)
	}
}

// TestAnnotationLimits: a part of a change that a limit refuses does not
// hold up the others, and what makes an entry smaller always passes.
// Counter-proofs: return from apply at the first refused part; ask the
// totals for a shorter note too; do not count the changes of a request in
// the totals.
func TestAnnotationLimits(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	_, inbox := w.imap(alice, "mail")
	for n := range 9 {
		w.save(inbox, n+1)
	}
	tagged := func(from, to int) (out []string) {
		for i := from; i < to; i++ {
			out = append(out, fmt.Sprintf("t%02d", i))
		}
		return out
	}
	on := func(n int, c store.AnnotationChange) store.AnnotationChange { c.SHA256 = annotationSHA(n); return c }
	text := func(s string, base pgtype.UUID) *store.NoteChange { return &store.NoteChange{Text: s, Base: base} }
	limits := func(what string, r store.AnnotationResult, want ...string) {
		t.Helper()
		if !slices.Equal(r.Limits, want) {
			t.Errorf("%s: limits %v, want %v", what, r.Limits, want)
		}
	}
	size := func() string {
		return w.str(`SELECT count(*) || ' ' || coalesce(sum(size), 0) || ' ' || coalesce(bool_and(size = octet_length(array_to_string(tags, '')) + coalesce(octet_length(note), 0)), true) FROM message_annotations WHERE user_id = $1`, alice.ID)
	}
	var none pgtype.UUID

	t.Run("tags of a message", func(t *testing.T) {
		w.change(alice.ID, on(1, store.AnnotationChange{AddTags: append(tagged(0, 19), "old")}))
		r := w.change(alice.ID, on(1, store.AnnotationChange{AddTags: tagged(20, 40), RemoveTags: []string{"old"}, Note: text("n", none)}))[0]
		limits("20 and 20 tags", r, store.LimitTagsPerMessage)
		if len(r.Current.Tags) != 32 || !slices.Equal(r.TagsNotAdded, tagged(33, 40)) || slices.Contains(r.Current.Tags, "old") || r.Note != store.NoteOK || r.Current.Note != "n" {
			t.Errorf("20 and 20 tags: %+v, current %+v", r, r.Current)
		}
		r = w.change(alice.ID, on(1, store.AnnotationChange{AddTags: []string{"t00", "x"}, RemoveTags: []string{"t01"}}))[0]
		limits("one off, one on", r)
		if len(r.Current.Tags) != 32 || r.TagsNotAdded != nil {
			t.Errorf("one off, one on: %+v", r)
		}
		w.change(alice.ID, on(1, store.AnnotationChange{RemoveTags: r.Current.Tags, Note: text("", r.Current.NoteVersion)}))
	})
	t.Run("size of a note", func(t *testing.T) {
		full := strings.Repeat("ü", store.MaxNoteBytes/2)
		r := w.change(alice.ID, on(2, store.AnnotationChange{Note: text(full, none)}))[0]
		if r.Note != store.NoteOK {
			t.Fatalf("a full note: %+v", r)
		}
		was := *r.Current
		r = w.change(alice.ID, on(2, store.AnnotationChange{AddTags: []string{"a"}, Note: text(full+"x", was.NoteVersion)}))[0]
		limits("one byte more", r, store.LimitNoteSize)
		if r.Note != store.NoteLimit || r.Current.Note != full || r.Current.NoteVersion != was.NoteVersion || !slices.Equal(r.Current.Tags, []string{"a"}) {
			t.Errorf("one byte more: %s with %d bytes", r.Note, len(r.Current.Note))
		}
		if r := w.change(alice.ID, on(2, store.AnnotationChange{Note: text(full+"x", none)}))[0]; r.Note != store.NoteConflict || r.Limits != nil {
			t.Errorf("too long on an old version: %s %v, want a conflict", r.Note, r.Limits)
		}
		r = w.change(alice.ID, on(2, store.AnnotationChange{RemoveTags: []string{"a"}, Note: text("  "+full+"\r\n", was.NoteVersion)}))[0]
		if r.Note != store.NoteOK {
			t.Errorf("counted before the stored form: %+v", r)
		}
		w.change(alice.ID, on(2, store.AnnotationChange{Note: text("", was.NoteVersion)}))
	})
	if got := size(); got != "0 0 true" {
		t.Fatalf("left over: %s", got)
	}
	t.Run("messages", func(t *testing.T) {
		defer store.SetAnnotationLimits(2, 1000)()
		r := w.change(alice.ID, on(1, store.AnnotationChange{AddTags: []string{"a"}}), on(2, store.AnnotationChange{AddTags: []string{"a"}}),
			on(3, store.AnnotationChange{AddTags: []string{"a"}, Note: text("n", none)}))
		limits("the second", r[1])
		limits("the third", r[2], store.LimitMessages)
		if r[2].Note != store.NoteLimit || !slices.Equal(r[2].TagsNotAdded, []string{"a"}) || r[2].Current != nil {
			t.Errorf("the third message: %+v", r[2])
		}
		// One goes and makes room in the same request; the entry at the
		// limit still takes a tag and a note.
		r = w.change(alice.ID, on(1, store.AnnotationChange{RemoveTags: []string{"a"}}), on(3, store.AnnotationChange{AddTags: []string{"b"}}),
			on(2, store.AnnotationChange{AddTags: []string{"b"}, Note: text("n", none)}), on(4, store.AnnotationChange{AddTags: []string{"b"}}))
		limits("in the room made", r[1])
		limits("an entry there already", r[2])
		limits("no room left", r[3], store.LimitMessages)
		if got := size(); got != "2 4 true" {
			t.Errorf("entries %s", got)
		}
		// Another user has totals of their own.
		_, box := w.imap(bob, "bobs")
		w.save(box, 1)
		limits("bob", w.change(bob.ID, on(1, store.AnnotationChange{AddTags: []string{"a"}}))[0])
		w.exec(`DELETE FROM message_annotations`)
	})
	t.Run("total size", func(t *testing.T) {
		defer store.SetAnnotationLimits(100, 10)()
		r := w.change(alice.ID, on(1, store.AnnotationChange{Note: text("12345", none)}), on(2, store.AnnotationChange{Note: text("12345", none)}),
			on(3, store.AnnotationChange{Note: text("x", none)}))
		limits("up to the limit", r[1])
		limits("one above, in the same request", r[2], store.LimitTotalSize)
		one, two := *r[0].Current, *r[1].Current
		r = w.change(alice.ID, on(1, store.AnnotationChange{AddTags: []string{"t"}, Note: text("123456", one.NoteVersion)}))
		limits("a tag and a longer note", r[0], store.LimitTotalSize)
		if r[0].Note != store.NoteLimit || !slices.Equal(r[0].TagsNotAdded, []string{"t"}) || r[0].Current.Note != "12345" {
			t.Errorf("a tag and a longer note: %+v", r[0])
		}
		// Above the limit, as after it was lowered: removing passes.
		store.SetAnnotationLimits(1, 3)
		r = w.change(alice.ID, on(1, store.AnnotationChange{Note: text("1234", one.NoteVersion)}), on(2, store.AnnotationChange{Note: text("", two.NoteVersion)}))
		if r[0].Note != store.NoteOK || r[0].Current.Note != "1234" || r[1].Note != store.NoteOK || r[1].Current != nil || r[0].Limits != nil || r[1].Limits != nil {
			t.Errorf("shorter and deleted: %+v", r)
		}
		store.SetAnnotationLimits(1, 5)
		r = w.change(alice.ID, on(1, store.AnnotationChange{AddTags: []string{"long", "t"}}))
		limits("the tag that fits", r[0], store.LimitTotalSize)
		if !slices.Equal(r[0].Current.Tags, []string{"t"}) {
			t.Errorf("the tag that fits: %+v", r[0].Current)
		}
		store.SetAnnotationLimits(1, 1)
		if r = w.change(alice.ID, on(1, store.AnnotationChange{RemoveTags: []string{"t"}})); len(r[0].Current.Tags) != 0 || r[0].Limits != nil {
			t.Errorf("a tag removed: %+v", r[0])
		}
		if got := size(); got != "1 4 true" {
			t.Errorf("entries %s", got)
		}
	})
}

// TestAnnotationInvalid: a malformed request changes nothing, also not the
// changes before the malformed one. Counter-proof: return true in
// validTag; skip normalizeChanges' check of the hash, of a tag in both
// lists, of NUL.
func TestAnnotationInvalid(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	w.save(inbox, 2)
	good := store.AnnotationChange{SHA256: annotationSHA(1), AddTags: []string{"good"}}
	add := func(tag string) store.AnnotationChange {
		return store.AnnotationChange{SHA256: annotationSHA(2), AddTags: []string{tag}}
	}
	for what, c := range map[string]store.AnnotationChange{
		"empty tag":         add(""),
		"long tag":          add(strings.Repeat("ü", 65)),
		"white space":       add("a "),
		"control character": add("a\tb"),
		"not NFC":           add("u\u0308"),
		"not UTF-8":         add("\xff"),
		"removed tag":       {SHA256: annotationSHA(2), RemoveTags: []string{""}},
		"both lists":        {SHA256: annotationSHA(2), AddTags: []string{"a"}, RemoveTags: []string{"a"}},
		"hash twice":        {SHA256: annotationSHA(1)},
		"no hash":           {SHA256: strings.ToUpper(annotationSHA(2))},
		"NUL in a note":     {SHA256: annotationSHA(2), Note: &store.NoteChange{Text: "a\x00b"}},
		"note not UTF-8":    {SHA256: annotationSHA(2), Note: &store.NoteChange{Text: "\xff"}},
	} {
		if _, err := w.st.ChangeAnnotations(w.ctx, alice.ID, []store.AnnotationChange{good, c}); !errors.Is(err, store.ErrAnnotationInvalid) {
			t.Errorf("%s: %v", what, err)
		}
	}
	many := make([]store.AnnotationChange, store.MaxAnnotationChanges+1)
	for i := range many {
		many[i].SHA256 = annotationSHA(i)
	}
	if _, err := w.st.ChangeAnnotations(w.ctx, alice.ID, many); !errors.Is(err, store.ErrAnnotationInvalid) {
		t.Errorf("%d changes: %v", len(many), err)
	}
	if got := w.entries(alice.ID); got != "0" {
		t.Errorf("%s entries after refused requests", got)
	}
	if r := w.change(alice.ID, good, add(strings.Repeat("ü", 64))); r[0].Current == nil || r[1].Current == nil {
		t.Errorf("valid tags: %+v", r)
	}
}

// TestAnnotationManyTags: the work for a request grows with its tags, not with
// their square: more than fit into a request of 1 MiB are answered within
// the bound for a hang. The rules stay: each tag
// counts once, the first 32 fit, and a tag in both lists refuses all.
// Counter-proof: look for a tag with slices.Contains in the lists of
// normalizeChanges.
func TestAnnotationManyTags(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	var on, off []string
	for i := range 300_000 {
		on, off = append(on, fmt.Sprintf("a%x", i)), append(off, fmt.Sprintf("r%x", i))
	}
	on = append(on, on[0])
	type answer struct {
		r   []store.AnnotationResult
		err error
	}
	send := func(c store.AnnotationChange) answer {
		t.Helper()
		done := make(chan answer, 1)
		go func() {
			r, err := w.st.ChangeAnnotations(w.ctx, alice.ID, []store.AnnotationChange{c})
			done <- answer{r, err}
		}()
		select {
		case a := <-done:
			return a
		case <-time.After(testwait.Limit(t)):
			t.Fatal("the request does not end")
			return answer{}
		}
	}
	a := send(store.AnnotationChange{SHA256: annotationSHA(1), AddTags: on, RemoveTags: off})
	w.must(a.err)
	if r := a.r[0]; !slices.Equal(r.Current.Tags, on[:32]) || !slices.Equal(r.TagsNotAdded, on[32:300_000]) || !slices.Equal(r.Limits, []string{store.LimitTagsPerMessage}) {
		t.Errorf("%d tags, %d not added, limits %v", len(r.Current.Tags), len(r.TagsNotAdded), r.Limits)
	}
	if a := send(store.AnnotationChange{SHA256: annotationSHA(1), AddTags: on, RemoveTags: append(off, on[100_000])}); !errors.Is(a.err, store.ErrAnnotationInvalid) {
		t.Errorf("a tag in both lists: %v", a.err)
	}
}

// TestAnnotationAudit: the entry is written with the change, names each
// changed message with counts and what became of the note, and never a tag, a
// text or a length; a request without an effect writes none, and one whose
// entry cannot be written changes nothing. Counter-proofs: leave out
// skipAudit; add the tags to annotationEffect.detail; say "set" for every
// note.
func TestAnnotationAudit(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	for n := 1; n <= 3; n++ {
		w.save(inbox, n)
	}
	change := func(action string, changes ...store.AnnotationChange) error {
		e := store.SelfEntry(store.ActorSession, action)
		e.SetUser(alice.ID, alice.Name)
		_, err := w.st.ChangeAnnotations(store.WithAudit(w.ctx, e), alice.ID, changes)
		return err
	}
	last := func() string {
		return w.str(`SELECT count(*) || ' ' || coalesce((SELECT details::text FROM audit_log WHERE action = 'annotation.change' ORDER BY id DESC LIMIT 1), '') FROM audit_log WHERE action = 'annotation.change'`)
	}
	expect := func(want string) {
		t.Helper()
		if got := last(); got != want {
			t.Errorf("entries %s\nwant %s", got, want)
		}
	}
	w.must(change("annotation.change",
		store.AnnotationChange{SHA256: annotationSHA(1), AddTags: []string{"secret1", "secret2"}, Note: &store.NoteChange{Text: "secret3"}},
		store.AnnotationChange{SHA256: annotationSHA(2), RemoveTags: []string{"none"}},
		store.AnnotationChange{SHA256: annotationSHA(3), AddTags: []string{"secret1"}},
		store.AnnotationChange{SHA256: annotationSHA(9), AddTags: []string{"secret1"}}))
	expect(fmt.Sprintf(`1 {"changes": [{"note": "set", "sha256": "%s", "tags_added": 2, "tags_removed": 0}, {"sha256": "%s", "tags_added": 1, "tags_removed": 0}], "messages": 2}`,
		annotationSHA(1), annotationSHA(3)))
	w.must(change("annotation.change", store.AnnotationChange{SHA256: annotationSHA(1), AddTags: []string{"secret1"}, Note: &store.NoteChange{Text: "other"}}))
	if got := last(); !strings.HasPrefix(got, "1 ") {
		t.Errorf("an entry without an effect: %s", got)
	}
	was, err := w.st.Annotations(w.ctx, alice.ID, []string{annotationSHA(1)})
	w.must(err)
	if err := change("no.such_action", store.AnnotationChange{SHA256: annotationSHA(1), RemoveTags: []string{"secret1"}}); !errors.Is(err, store.ErrAuditUnavailable) {
		t.Errorf("an entry that cannot be written: %v", err)
	}
	if now, err := w.st.Annotations(w.ctx, alice.ID, []string{annotationSHA(1)}); err != nil || !reflect.DeepEqual(now, was) {
		t.Errorf("changed without its entry: %+v %v", now, err)
	}
	w.must(change("annotation.change", store.AnnotationChange{SHA256: annotationSHA(1), RemoveTags: []string{"secret1"}, Note: &store.NoteChange{Base: was.Entries[0].NoteVersion}}))
	expect(fmt.Sprintf(`2 {"changes": [{"note": "removed", "sha256": "%s", "tags_added": 0, "tags_removed": 1}], "messages": 1}`, annotationSHA(1)))
}

// TestAnnotationPage: the walk returns every visible entry once, by hash;
// a page ends at its number of entries or of bytes and leaves out what the
// user does not see, so one can be empty before the end. Counter-proofs:
// end the walk at an empty page; leave the size out of the page's end.
func TestAnnotationPage(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	_, box := w.imap(bob, "own")
	_, err := w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID)
	w.must(err)
	for n := 1; n <= 7; n++ {
		if n >= 2 && n <= 4 {
			w.save(inbox, n)
		} else {
			w.save(box, n)
		}
		w.note(bob.ID, n, fmt.Sprint(n)) // 4 bytes with its tag
	}
	w.must(w.st.UnshareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID))
	walk := func() string {
		t.Helper()
		var pages []string
		for after := ""; ; {
			page, next, err := w.st.AnnotationPage(w.ctx, bob.ID, after)
			w.must(err)
			s := ""
			for _, a := range page.Entries {
				s += a.Note
			}
			pages = append(pages, s)
			if next == "" {
				return strings.Join(pages, "|")
			}
			if next <= after || len(pages) > 9 {
				t.Fatalf("after %q comes %q: %q", after, next, pages)
			}
			after = next
		}
	}
	if got := walk(); got != "1567" {
		t.Errorf("one page: %q", got)
	}
	func() {
		defer store.SetAnnotationPages(2, 1000)()
		if got := walk(); got != "1||56|7" {
			t.Errorf("pages of 2 entries: %q", got)
		}
	}()
	func() {
		defer store.SetAnnotationPages(100, 12)()
		if got := walk(); got != "1|56|7" {
			t.Errorf("pages of 12 bytes: %q", got)
		}
	}()
	defer store.SetAnnotationPages(100, 1)()
	if got := walk(); got != "1||||5|6|7" {
		t.Errorf("entries larger than a page: %q", got)
	}
	// The sweep in pages of its own.
	store.SetAnnotationPages(2, 1000)
	w.sweep(3)
	if got := walk(); got != "15|67" {
		t.Errorf("after the sweep: %q", got)
	}
}

// TestAnnotationUserRemoval: a user is removed while a writer holds one
// entry and then inserts another, and while the sweep deletes two. Both
// sides finish, and no entry is left. Counter-proof: leave out
// KeyShareUser in ChangeAnnotations, and in the sweep: a deadlock (40P01)
// in each case.
func TestAnnotationUserRemoval(t *testing.T) {
	setup := func(t *testing.T) (w *offlineWorld, bob *store.User, mail *store.Account) {
		w = newOfflineWorld(t)
		w.st.Close() // the settings below are read when a connection opens
		w.exec(`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET enable_indexscan = off', current_database());
			EXECUTE format('ALTER DATABASE %I SET enable_bitmapscan = off', current_database()); END $$`)
		st, err := store.Open(w.ctx, w.url)
		w.must(err)
		t.Cleanup(st.Close)
		w.st = st
		alice := w.user("alice")
		bob = w.user("bob")
		var inbox *store.Folder
		mail, inbox = w.imap(alice, "mail")
		w.save(inbox, 1)
		w.save(inbox, 2)
		_, err = w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID)
		w.must(err)
		return w, bob, mail
	}
	t.Run("writer", func(t *testing.T) {
		w, bob, _ := setup(t)
		w.note(bob.ID, 1, "one")
		f := newLockFixtureOn(t, w.st, w.url)
		insert := pauseRule{match: func(sql string, args []any) bool {
			return strings.Contains(sql, "-- name: SaveAnnotation ") && args[1] == any(annotationSHA(2))
		}}
		err1, err2 := f.run(insert, func() error {
			r, err := f.traced.ChangeAnnotations(w.ctx, bob.ID, []store.AnnotationChange{
				{SHA256: annotationSHA(1), AddTags: []string{"new"}}, {SHA256: annotationSHA(2), AddTags: []string{"new"}}})
			if err == nil && (r[0].Current == nil || r[1].Current == nil) {
				t.Errorf("the writer: %+v", r)
			}
			return err
		}, func() error { return f.traced.DeleteUser(w.ctx, bob.ID) })
		noError(t, "the writer", err1)
		noError(t, "the removal", err2)
		if got := w.str(`SELECT count(*) FROM message_annotations`); got != "0" {
			t.Errorf("%s entries left", got)
		}
		if _, err := w.st.ChangeAnnotations(w.ctx, bob.ID, nil); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a write of a removed user: %v, want ErrNotFound", err)
		}
	})
	t.Run("sweep", func(t *testing.T) {
		w, bob, mail := setup(t)
		// The cascade reads the table in full and so meets the second hash
		// first; the sweep goes by hash.
		w.note(bob.ID, 2, "two")
		w.note(bob.ID, 1, "one")
		w.must(w.st.UnshareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID))
		tx := w.begin()
		if _, err := tx.Exec(w.ctx, `SELECT 1 FROM message_annotations WHERE sha256 = $1 FOR UPDATE`, annotationSHA(1)); err != nil {
			t.Fatal(err)
		}
		swept, removed := make(chan error, 1), make(chan error, 1)
		go func() {
			n, err := w.st.SweepAnnotations(w.ctx)
			if err == nil && n != 2 {
				err = fmt.Errorf("deleted %d entries, want 2", n)
			}
			swept <- err
		}()
		waitForLockWait(t, w.c, swept)
		go func() { removed <- w.st.DeleteUser(w.ctx, bob.ID) }()
		waitForRow(t, w.c, removed, "both to wait for a lock", `SELECT count(*) / 2 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`)
		w.must(tx.Commit(w.ctx))
		noError(t, "the sweep", recvErr(t, swept, "the sweep"))
		noError(t, "the removal", recvErr(t, removed, "the removal"))
		if got := w.str(`SELECT count(*) FROM message_annotations`); got != "0" {
			t.Errorf("%s entries left", got)
		}
	})
}

// TestDeleteUserAnnotations: the removal of a user deletes their entries,
// names their number in its audit entry, only above 0, and logs none of
// them; the entries of others stay. Counter-proofs: drop the EXISTS from
// offline_log_annotation: two entries of kind 4; write annotations_removed
// always: carol's entry has it as 0.
func TestDeleteUserAnnotations(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob, carol := w.user("alice"), w.user("bob"), w.user("carol")
	mail, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	w.save(inbox, 2)
	_, err := w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID)
	w.must(err)
	w.note(bob.ID, 1, "one")
	w.note(bob.ID, 2, "two")
	w.note(alice.ID, 1, "of alice")
	const logged = `SELECT count(*) FROM offline_changes WHERE kind = 4`
	before := w.str(logged)
	for user, want := range map[*store.User]any{bob: int64(2), carol: nil} {
		e := store.TargetedEntry(store.ActorCLI, "user.remove")
		w.must(w.st.DeleteUser(store.WithAudit(w.ctx, e), user.ID))
		if got := e.Details["annotations_removed"]; got != want {
			t.Errorf("%s: annotations_removed %v, want %v", user.Name, got, want)
		}
	}
	if got := w.entries(bob.ID); got != "0" {
		t.Errorf("bob has %s entries left", got)
	}
	if got := w.notes(alice.ID); got != "of alice" {
		t.Errorf("alice's note: %q", got)
	}
	if after := w.str(logged); after != before {
		t.Errorf("%s log entries of kind 4, before %s", after, before)
	}
}

// TestAnnotationChangeLog: a new, changed and deleted entry each write one
// entry of kind 4 with the user and the message; a change without effect
// and a change of form, which keeps the version, write none. The device
// here has no scope annotate and learns nothing (TestOfflineAnnotationEvents
// has one). Counter-proof: drop the WHEN of
// message_annotations_offline_update.
func TestAnnotationChangeLog(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	c := w.client(alice.ID)
	sha := annotationSHA(1)
	logged := func(what string, want string) {
		t.Helper()
		got := w.str(`SELECT count(*) || ' ' || coalesce(bool_and(user_id = $1 AND sha256 = $2), true) FROM offline_changes WHERE kind = 4`, alice.ID, sha)
		if got != want+" true" {
			t.Errorf("%s: %s, want %s true", what, got, want)
		}
	}
	change := func(c store.AnnotationChange) { t.Helper(); c.SHA256 = sha; w.change(alice.ID, c) }
	change(store.AnnotationChange{AddTags: []string{"a"}})
	logged("a new entry", "1")
	change(store.AnnotationChange{AddTags: []string{"a"}})
	logged("no effect", "1")
	change(store.AnnotationChange{AddTags: []string{"b"}})
	logged("a changed entry", "2")
	w.exec(`UPDATE message_annotations SET crypt_version = 1, crypt_key_id = 1, sealed = 'x', tags = NULL`)
	logged("sealed", "2")
	w.exec(`UPDATE message_annotations SET crypt_version = 0, crypt_key_id = NULL, sealed = NULL, tags = '{a,b}'`)
	logged("opened", "2")
	change(store.AnnotationChange{RemoveTags: []string{"a", "b"}})
	logged("a deleted entry", "3")
	c.unchanged()
	if c.locs[loc].ID != loc {
		t.Error("the offline copy lost its location")
	}
}

// annotationFiles may name the table or the store's functions for it.
var annotationFiles = []string{
	"internal/contentcrypt/seal.go",
	"internal/store/annotations.go",
	"internal/store/annotations_seal.go",
	"internal/store/content_keys.go",
	"internal/store/content_rights.go",
	"internal/store/db/annotations.sql.go",
	"internal/store/db/models.go",
	"internal/store/offline.go", // the versions, for the user's own devices
	"internal/store/offline_feed.go",
	"internal/store/migrations/00061_message_annotations.sql",
	"internal/store/queries/annotations.sql",
	"internal/store/users.go",
	"internal/web/annotations.go",
	"internal/web/auth.go",
}

// TestAnnotationsOnlyHere: no other file has to do with tags and notes, so
// that no export, attestation or search can hold them. Counter-proof: read
// message_annotations in queries/gobd.sql.
func TestAnnotationsOnlyHere(t *testing.T) {
	names := regexp.MustCompile(`message_annotations|MessageAnnotation|Annotations?(Page|Users|Totals|Keys|Of|Versions)?\(`)
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	for _, top := range []string{"cmd", "internal", "tools"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			ext := filepath.Ext(path)
			if d.IsDir() || ext != ".go" && ext != ".sql" || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path) //nolint:gosec // the module's own files
			if err != nil || !names.Match(src) {
				return err
			}
			rel, err := filepath.Rel(root, path)
			found[filepath.ToSlash(rel)] = true
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for path := range found {
		if !slices.Contains(annotationFiles, path) {
			t.Errorf("%s has to do with users' own tags and notes: they are read for their author only (docs/development/architecture.md, \"Tags and notes\")", path)
		}
	}
	for _, path := range annotationFiles {
		if !found[path] {
			t.Errorf("%s is listed and names nothing", path)
		}
	}
}
