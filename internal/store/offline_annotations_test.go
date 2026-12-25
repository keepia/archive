package store_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Tags and notes in the offline feed (pklnx/archivum#269, part 3): a
// device with the scope annotate learns that an entry of its user changed,
// as it learns of a changed text; any other device learns nothing.

// annotating is a client whose device has the scope annotate.
func (w *offlineWorld) annotating(user int64) *offlineClient {
	w.t.Helper()
	c := &offlineClient{w: w, user: user, device: w.device(user), annotates: true, offlineContents: newOfflineContents()}
	w.exec(`UPDATE devices SET scopes = '{read,annotate}' WHERE id = $1`, c.device)
	c.sync()
	c.resyncs = 0
	return c
}

// annotated expects the value of a location in the copy: that of the
// entry, or none for nil.
func (c *offlineClient) annotated(location int64, a *store.Annotation) {
	c.w.t.Helper()
	want := ""
	if a != nil {
		want = a.Version.String()
	}
	if got := c.locs[location].Annotation; got == nil || *got != want {
		c.w.t.Fatalf("location %d has %v, want %q", location, got, want)
	}
}

// tag adds or removes a tag on message n and returns the entry after it.
func (w *offlineWorld) tag(user int64, n int, tag string, on bool) *store.Annotation {
	w.t.Helper()
	c := store.AnnotationChange{SHA256: annotationSHA(n)}
	if on {
		c.AddTags = []string{tag}
	} else {
		c.RemoveTags = []string{tag}
	}
	r := w.change(user, c)[0]
	if r.Result != store.AnnotationDone {
		w.t.Fatalf("a tag on message %d: %+v", n, r)
	}
	return r.Current
}

// TestOfflineAnnotationEvents: a new, changed and deleted entry, and one
// the sweep deletes, reach every location of the message in the user's
// accounts, once each; a change that commits after a later one was read is
// delayed, not lost. A change without effect and the entries of others
// bring nothing. Counter-proofs: drop
// message_annotations_offline_delete; read the entries up to the next
// transaction id instead of the oldest open one (annotationChanges gets
// feed.NextXid).
func TestOfflineAnnotationEvents(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	_, workBox := w.imap(alice, "work")
	_, bobBox := w.imap(bob, "bobs")
	one, again, two := w.save(inbox, 1), w.save(workBox, 1), w.save(inbox, 2)
	w.save(bobBox, 1)
	was := w.note(alice.ID, 2, "from before the first walk")
	c := w.annotating(alice.ID)
	c.check()
	c.annotated(one, nil)
	c.annotated(two, &was)

	a := w.note(alice.ID, 1, "new")
	c.changed(one, again)
	c.annotated(again, &a)
	c.unchanged()
	c.annotated(one, w.tag(alice.ID, 1, "tag", true))
	c.unchanged()
	w.note(bob.ID, 1, "of bob")
	c.unchanged()

	b := w.tag(alice.ID, 1, "second", true)
	if b.Version == a.Version {
		t.Fatal("the version stayed")
	}
	c.changed(one, again)
	c.annotated(one, b)
	r := w.change(alice.ID, store.AnnotationChange{SHA256: b.SHA256, Note: &store.NoteChange{Text: "other", Base: b.NoteVersion}})[0]
	c.changed(one, again)
	c.annotated(one, r.Current)
	c.unchanged()

	r = w.change(alice.ID, store.AnnotationChange{SHA256: b.SHA256, RemoveTags: []string{"tag", "second"}, Note: &store.NoteChange{Base: r.Current.NoteVersion}})[0]
	if r.Current != nil {
		t.Fatalf("not deleted: %+v", r)
	}
	c.changed(one, again)
	c.annotated(one, nil)
	c.unchanged()

	// The sweep reads an entry on a message that is gone, the message
	// comes again, and the sweep deletes the entry after the device read
	// both.
	w.must(w.purge(mail.ID))
	c.sync()
	f := newLockFixtureOn(t, w.st, w.url)
	var back int64
	f.whilePaused(at("KeyShareUser", 0, alice.ID), func() error {
		n, err := f.traced.SweepAnnotations(w.ctx)
		if err == nil && n != 1 {
			err = errors.New("the sweep did not delete the entry")
		}
		return err
	}, func() {
		back = w.save(workBox, 2)
		c.sync()
		c.annotated(back, &was)
	})
	c.sync()
	c.annotated(back, nil)
	c.check()

	t.Run("late commit", func(t *testing.T) {
		w.settled()
		early := w.begin()
		if _, err := early.Exec(w.ctx, `INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, $2, gen_random_uuid(), 1, '{x}')`,
			alice.ID, annotationSHA(1)); err != nil {
			t.Fatal(err)
		}
		// More than a page holds: one that read them would end behind the
		// open change.
		w.tag(alice.ID, 2, "late", true)
		late := w.tag(alice.ID, 2, "later", true)
		w.feed.SetLimits(1, 100)
		p, err := w.feed.Changes(w.ctx, c.user, c.device, c.cursor)
		w.must(err)
		c.take(p)
		w.feed.SetLimits(100, 100)
		w.must(early.Commit(w.ctx))
		c.changed(again, back)
		c.annotated(back, late)
		if v := c.locs[again].Annotation; v == nil || *v == "" {
			t.Error("the change that committed late was lost")
		}
		c.unchanged()
	})
	if c.resyncs != 0 {
		t.Fatal("synced again")
	}
}

// TestOfflineAnnotationBound: entries on messages seen only through a
// share are read and skipped, up to the scan limit, and the page then ends
// at the last one read. With the bound of the text entries the smaller one
// counts, whichever that is. Counter-proofs: leave out the bound of
// annotationChanges (end); let the larger bound count; let that of the
// texts always count.
func TestOfflineAnnotationBound(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice, bob := w.user("alice"), w.user("bob")
	_, inbox := w.imap(alice, "mail")
	shared, bobBox := w.imap(bob, "bobs")
	mine, text := w.save(inbox, 1), w.save(inbox, 2)
	var copies []store.MessageKey
	for n := range 8 {
		copies = append(copies, w.copyOf(w.save(bobBox, 10+n)))
	}
	_, err := w.st.ShareAccount(w.ctx, w.account(shared.ID).Ref(), alice.ID)
	w.must(err)
	w.exec(`UPDATE messages SET index_version = 1`)
	c := w.annotating(alice.ID)
	w.feed.SetLimits(2, 3)

	foreignNotes := func(tag string) {
		for n := range copies {
			w.tag(alice.ID, 10+n, tag, true)
		}
	}
	reindex := func(ks ...store.MessageKey) {
		for _, k := range ks {
			w.exec(`UPDATE messages SET index_version = index_version % 2 + 1 WHERE store_id = $1 AND sha256 = $2`, k.Store, k.SHA256)
		}
	}
	// arrived syncs to the end and expects both changes.
	arrived := func(what string, a *store.Annotation, oldText string) {
		t.Helper()
		c.sync()
		if v := c.locs[mine].Annotation; v == nil || *v != a.Version.String() {
			t.Errorf("%s: the change of the own entry was lost", what)
		}
		if oldText != "" && c.locs[text].Text == oldText {
			t.Errorf("%s: the change of the own text was lost", what)
		}
		c.check()
		c.unchanged()
	}

	foreignNotes("a")
	a := w.tag(alice.ID, 1, "a", true)
	for i := range 2 {
		if p := c.next(); !p.More || len(p.Locations)+len(p.Removed) != 0 {
			t.Fatalf("page %d of the skipped entries: %+v", i, p)
		}
	}
	arrived("alone", a, "")

	// Location entries behind the bound fill the page.
	foreignNotes("b")
	a = w.tag(alice.ID, 1, "b", true)
	for n := range 4 {
		w.save(inbox, 20+n)
	}
	arrived("before new locations", a, "")

	// The tags reach their limit first, then the texts.
	was := c.locs[text].Text
	foreignNotes("c")
	a = w.tag(alice.ID, 1, "c", true)
	reindex(copies...)
	reindex(w.copyOf(text))
	arrived("tags before texts", a, was)

	// The other way round.
	was = c.locs[text].Text
	reindex(copies...)
	reindex(w.copyOf(text))
	foreignNotes("d")
	a = w.tag(alice.ID, 1, "d", true)
	arrived("texts before tags", a, was)
}

// TestOfflineAnnotationPages: more changed entries than a page holds, some
// on messages in several places: each page ends after a whole entry, and
// none is lost. Counter-proof: end a full page at the last entry read
// instead of the last one in it.
func TestOfflineAnnotationPages(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	archive := w.folder(mail.ID, "Archive")
	for n := range 7 {
		w.save(inbox, n+1)
		w.save(archive, n+1)
	}
	c := w.annotating(alice.ID)
	w.feed.SetLimits(2, 100)
	for n := range 7 {
		w.tag(alice.ID, n+1, "x", true)
	}
	for i, want := range []int{4, 4, 4, 2} {
		if p := c.next(); len(p.Locations) != want || p.More != (i < 3) {
			t.Fatalf("page %d: %d locations, more %v", i, len(p.Locations), p.More)
		}
	}
	c.check()
	c.unchanged()
}

// TestOfflineAnnotationScope: a device without the scope annotate gets no
// value and no page for the entries, in the feed and the walk, and its
// other changes as before. Counter-proofs: always read the entries in
// readPage; always set the value there, or in Walk.
func TestOfflineAnnotationScope(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	plain, with := w.client(alice.ID), w.annotating(alice.ID)
	none := func(what string, ls map[int64]store.OfflineLocation) {
		t.Helper()
		if l := ls[loc]; l.ID != loc || l.Annotation != nil {
			t.Fatalf("%s: %+v, want no value", what, l)
		}
	}
	w.feed.SetLimits(1, 2)
	var a *store.Annotation
	for _, tag := range []string{"a", "b", "c", "d"} {
		a = w.tag(alice.ID, 1, tag, true)
	}
	if p := plain.changed(); p.More {
		t.Fatal("the entries fill a page of a device without the scope")
	}
	none("the walk", plain.walk(mail.ID))
	with.sync()
	with.check()
	with.annotated(loc, a)

	w.exec(`UPDATE message_locations SET flags = '{x}' WHERE id = $1`, loc)
	plain.changed(loc)
	none("the feed", plain.locs)
	with.changed(loc)
	with.annotated(loc, a)
}

// TestOfflineAnnotationOwnMailOnly: tags and notes on messages seen only
// through a share, by address, or in an account whose group rules out
// offline copies bring the device nothing, not even an ID; when the same
// message is in an account the device may copy, its location there has the
// value. Counter-proof: look the locations up in the accounts of the
// ViewerScope.
func TestOfflineAnnotationOwnMailOnly(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	alice, bob := w.user("alice"), w.user("bob")
	shared, sharedBox := w.imap(alice, "mail")
	jour := w.journal(alice, "journal")
	_, ownBox := w.imap(bob, "own")
	secret, secretBox := w.imap(bob, "secret")
	w.save(sharedBox, 1)
	_, err := w.receive(jour.ID, 2, "bob@example.com")
	w.must(err)
	w.save(secretBox, 3)
	w.save(ownBox, 4)
	_, err = w.st.ShareAccount(w.ctx, w.account(shared.ID).Ref(), bob.ID)
	w.must(err)
	_, err = w.st.AddAddressAccess(w.ctx, w.account(jour.ID).Ref(), bob.ID, "bob@example.com", "2000-01-01", "")
	w.must(err)
	w.must(w.encrypt(secret.ID, true))
	w.exec(`UPDATE customer_groups SET no_offline_copies = true`)

	c, owner := w.annotating(bob.ID), w.annotating(alice.ID)
	entries := map[int]*store.Annotation{}
	for n := 1; n <= 3; n++ {
		entries[n] = w.tag(bob.ID, n, "x", true)
	}
	c.unchanged()
	owner.unchanged()
	if len(c.locs) != 1 {
		t.Fatalf("the copy has %v", c.locs)
	}
	for n := 1; n <= 3; n++ {
		loc := w.save(ownBox, n)
		c.changed(loc)
		c.annotated(loc, entries[n])
		entries[n] = w.tag(bob.ID, n, "y", true)
		c.changed(loc)
		c.annotated(loc, entries[n])
	}
	if ids := []int64{shared.ID, jour.ID, secret.ID}; slices.ContainsFunc(ids, func(id int64) bool { return c.accounts[id] }) {
		t.Fatalf("the copy has the accounts %v", c.accounts)
	}
}
