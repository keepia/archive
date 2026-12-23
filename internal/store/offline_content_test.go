package store_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// What a device fetches for its copy (#245, part 4): the named cases of
// texts and envelopes, a restore between two fetches, and the limits. The
// client's check compares every record with a fresh fetch and the
// database; TestOfflineRandom does so after every operation.

// got returns the records fetched since the last call.
func (c *offlineClient) got() [2]int {
	n := [2]int{c.fetchedTexts, c.fetchedEnvelopes}
	c.fetchedTexts, c.fetchedEnvelopes = 0, 0
	return n
}

// fetched expects so many texts and envelopes since the last call.
func (c *offlineClient) fetched(what string, texts, envelopes int) {
	c.w.t.Helper()
	if n := c.got(); n != [2]int{texts, envelopes} {
		c.w.t.Fatalf("%s: fetched %d texts and %d envelopes, want %d and %d", what, n[0], n[1], texts, envelopes)
	}
}

func (c *offlineClient) text(location int64) store.OfflineText {
	l := c.locs[location]
	return c.texts[textKey{l.SHA256, l.Text}]
}

// TestOfflineContentEnvelopes: a message held through IMAP and then
// received by the own journal account brings its envelope and no second
// text; when the journal location goes, by purge, retention or a move of
// its account, the envelope goes and the message stays. Counter-proofs:
// keep envelopes.revision unchanged on a merge (the envelope with the new
// recipient is not fetched); drop the DELETE trigger of the locations.
func TestOfflineContentEnvelopes(t *testing.T) {
	for _, how := range []string{"purged", "retention", "moved"} {
		t.Run(how, func(t *testing.T) {
			w := newOfflineWorld(t)
			if how != "retention" {
				// One copy for both accounts; retention deletes a copy when
				// it may go from every location, so there each has its own.
				storetest.Deduplicate(t, w.st)
			}
			alice, bob := w.user("alice"), w.user("bob")
			_, inbox := w.imap(alice, "mail")
			jour := w.journal(alice, "journal")
			imap := w.save(inbox, 1)
			c := w.client(alice.ID)
			c.fetched("first sync", 1, 0)

			rec, err := w.receive(jour.ID, 1, "a@example.com")
			w.must(err)
			c.changed(rec)
			c.fetched("received by the journal", 0, 1)
			if e := c.envelopes[rec]; e.MailFrom != "sender@example.com" || !slices.Equal(e.RcptTo, []string{"a@example.com"}) || e.HELO != "mx.example.com" || !e.ReceivedAt.Equal(*old) {
				t.Fatalf("envelope %+v", e)
			}
			_, err = w.receive(jour.ID, 1, "b@example.com")
			w.must(err)
			c.changed(rec)
			c.fetched("another recipient", 0, 1)
			if e := c.envelopes[rec]; !slices.Equal(e.RcptTo, []string{"a@example.com", "b@example.com"}) {
				t.Fatalf("recipients %v", e.RcptTo)
			}

			switch how {
			case "purged":
				w.must(w.purge(jour.ID))
			case "retention":
				_, err := w.st.AddRetentionRule(w.ctx, store.NewRetentionRule{AccountID: jour.ID, Years: 1})
				w.must(err)
				if n, err := w.retention(); err != nil || n != 1 {
					t.Fatalf("retention: %d %v", n, err)
				}
			case "moved":
				w.must(w.st.SetAccountOwner(w.ctx, w.account(jour.ID).Ref(), bob.ID, false))
			}
			c.next()
			c.check()
			c.fetched(how, 0, 0)
			if len(c.envelopes) != 0 || len(c.locs) != 1 || c.text(imap).Body != "body 1" {
				t.Fatalf("%d envelopes, locations %v", len(c.envelopes), c.locs)
			}
		})
	}
}

// TestOfflineContentAttachments: a new location that shows the attachment
// text where the old one did not brings it, and when that location goes,
// so does the attachment text, while the body stays. Counter-proofs: leave
// attachment_text_ok out of OfflineAttachmentTexts (the old location shows
// the text), or out of the tag (nothing is fetched).
func TestOfflineContentAttachments(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	work, workBox := w.imap(alice, "work")
	one := w.save(inbox, 1)
	w.must(w.extract(w.copyOf(one), pdf(1, "ok", "Rechnung"), pdf(2, "no_text", "")))
	w.exec(`UPDATE message_locations SET attachment_text_ok = false WHERE id = $1`, one)
	c := w.client(alice.ID)
	c.fetched("first sync", 1, 0)
	if a := c.text(one).Attachments; a == nil || len(a) != 0 {
		t.Fatalf("a location without attachment text has %+v", a)
	}

	two := w.save(workBox, 1)
	w.exec(`UPDATE message_locations SET attachment_text_ok = true WHERE id = $1`, two)
	c.changed(two)
	c.fetched("a location that shows it", 1, 0)
	want := []store.OfflineAttachment{{Part: 1, Filename: "a.pdf", Status: "ok", Text: "Rechnung"}, {Part: 2, Filename: "a.pdf", Status: "no_text"}}
	if got := c.text(two).Attachments; !slices.Equal(got, want) || len(c.text(one).Attachments) != 0 {
		t.Fatalf("attachments %+v and %+v, want %+v and none", got, c.text(one).Attachments, want)
	}

	w.must(w.purge(work.ID))
	c.next()
	c.check()
	c.fetched("that location gone", 0, 0)
	if len(c.texts) != 1 || c.text(one).Body != "body 1" || len(c.text(one).Attachments) != 0 {
		t.Fatalf("texts %+v", c.texts)
	}
}

// TestOfflineContentSealed: content encryption switched on and off, and
// sealed again under a new key, changes no field of any record, the thread
// included; the text is not fetched again, the envelope is, for its value
// changed. Without open keys nothing is sent. Counter-proofs: deliver the
// row's thread key (GetMessageSummary) as thread; leave out the opened
// attachment texts.
func TestOfflineContentSealed(t *testing.T) {
	w := newOfflineWorld(t)
	k1, k2 := newRawKey(t), newRawKey(t)
	w.allowEncryption()
	w.st.SetContentKeys(rawKeys(t, k1))
	alice := w.user("alice")
	jour := w.journal(alice, "journal")
	var ids []int64
	for n := 1; n <= 4; n++ { // with and without a thread, and without a date
		id, err := w.receive(jour.ID, n, "a@example.com", "b@example.com")
		w.must(err)
		w.must(w.extract(w.copyOf(id), pdf(1, "ok", "Rechnung"), store.AttachmentText{Part: 2, Filename: "b.docx", Status: "truncated", Text: "Angeb", Office: true}))
		ids = append(ids, id)
	}
	c := w.client(alice.ID)
	c.fetched("first sync", 4, 4)
	all := store.OfflineIDs{Texts: ids, Envelopes: ids}
	plain := c.fetch(all, 1<<30)
	if x := plain.Texts[0]; len(x.Attachments) != 2 || x.Attachments[0].Text != "Rechnung" || x.Attachments[1].Text != "Angeb" || x.Thread != "first@example.com" {
		t.Fatalf("plaintext record %+v", x)
	}
	same := func(what string, sealed int, key string) {
		t.Helper()
		if n := w.str(`SELECT count(*) FROM messages WHERE crypt_version <> 0 AND sealed_meta IS NOT NULL`); n != []string{"0", "4"}[sealed] {
			t.Fatalf("%s: %s sealed rows", what, n)
		}
		if k := w.str(`SELECT coalesce(max(crypt_key_id), 0) FROM messages`); k != key {
			t.Fatalf("%s: under key %s, want %s", what, k, key)
		}
		c.next()
		c.check()
		c.fetched(what, 0, 4)
		now := c.fetch(all, 1<<30)
		if !reflect.DeepEqual(now.Texts, plain.Texts) {
			t.Fatalf("%s:\n%+v\nplaintext was\n%+v", what, now.Texts, plain.Texts)
		}
		for i, e := range now.Envelopes {
			e.Value = plain.Envelopes[i].Value
			if !reflect.DeepEqual(e, plain.Envelopes[i]) {
				t.Fatalf("%s: envelope %+v, plaintext was %+v", what, e, plain.Envelopes[i])
			}
		}
	}
	w.must(w.encrypt(jour.ID, true))
	same("sealed", 1, "1")
	_, err := w.st.RekeyContentKeys(w.ctx, 2, func(uint16) (uint32, []byte, error) { return 2, make([]byte, 60), nil },
		func(store.ContentKey) (uint32, []byte, bool, error) { return 2, make([]byte, 60), true, nil })
	w.must(err)
	w.st.SetContentKeys(rawKeys(t, k1, k2))
	w.must(w.convert(jour.ID))
	same("under a new key", 1, "2")

	w.st.SetContentKeys(nil)
	for _, ask := range []store.OfflineIDs{{Texts: ids[:1]}, {Envelopes: ids[:1]}} {
		if got, err := w.st.OfflineContent(w.ctx, alice.ID, c.device, ask, 1<<30); !errors.Is(err, contentcrypt.ErrKeysNotOpen) || got != nil {
			t.Fatalf("%v without keys: %+v %v", ask, got, err)
		}
	}
	w.st.SetContentKeys(rawKeys(t, k1, k2))
	w.must(w.encrypt(jour.ID, false))
	same("opened again", 0, "0")
}

// TestOfflineContentStores: the same message in two stores has one thread
// and one tag, also where its last Office text was cut at another length;
// without a date the tags differ and each text has the sort date of its
// copy; a store split and a separation fetch nothing. Counter-proofs:
// leave created_at out of the tag; put the text's length into it.
func TestOfflineContentStores(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	_, workBox := w.imap(alice, "work")
	_, bobBox := w.imap(bob, "bobs")
	a, b := w.save(inbox, 1), w.save(workBox, 1)
	w.save(bobBox, 1)
	storetest.Upgraded(t, w.url)
	c := w.client(alice.ID)
	c.fetched("first sync", 1, 0)
	w.must(w.split())
	c.next()
	c.check()
	c.fetched("the storage split", 0, 0)
	_, err := w.st.SwitchStore(w.ctx, mail.ID, store.SwitchSeparate)
	w.must(err)
	w.must(w.separate(mail.ID))
	c.next()
	c.check()
	c.fetched("the separation", 0, 0)
	if w.copyOf(a).Store == w.copyOf(b).Store {
		t.Fatal("both locations are in one store")
	}

	cut := func(text string) store.AttachmentText {
		return store.AttachmentText{Part: 1, Filename: "a.docx", Status: "truncated", Text: text, Office: true}
	}
	w.must(w.extract(w.copyOf(a), cut("Angebot")))
	w.must(w.extract(w.copyOf(b), cut("Ange")))
	c.next()
	c.check()
	c.fetched("one text, cut at two lengths", 1, 0)
	got := c.fetch(store.OfflineIDs{Texts: []int64{a, b}}, 1<<30).Texts
	if got[0].Tag != got[1].Tag || got[0].Thread != got[1].Thread || got[0].Attachments[0].Status != "truncated" || got[1].Attachments[0].Status != "truncated" ||
		got[0].Attachments[0].Text != "Angebot" || got[1].Attachments[0].Text != "Ange" {
		t.Fatalf("two copies: %+v", got)
	}

	undated, apart := w.save(inbox, 3), w.save(workBox, 3)
	c.changed(undated, apart)
	c.fetched("without a date", 2, 0)
	x, y := c.text(undated), c.text(apart)
	if x.Tag == y.Tag || x.Thread != y.Thread || x.SortAt.Equal(*y.SortAt) || x.SentAt != nil || y.SentAt != nil {
		t.Fatalf("two copies without a date: %+v and %+v", x, y)
	}
}

// TestOfflineContentRestore: after a restore the database gives out IDs
// and revisions again with other content, and the copy never keeps what
// they stood for before. Counter-proofs: leave the epoch out of
// envelopeValue ("the same envelope"); leave epoch and hash out ("the
// location of another message"); compare only the location ID in keep
// ("between entry and fetch"); answer ErrResyncRequired without a new
// epoch ("set back in place"); keep the envelopes over a new sign-in
// ("snapshot").
func TestOfflineContentRestore(t *testing.T) {
	type restored struct {
		w     *offlineWorld
		c     *offlineClient
		jour  *store.Account
		inbox *store.Folder
		rec   int64
	}
	// A backup of an envelope for a@, then b@ is added and fetched.
	begin := func(t *testing.T) restored {
		w := newOfflineWorld(t)
		alice := w.user("alice")
		_, inbox := w.imap(alice, "mail")
		jour := w.journal(alice, "journal")
		rec, err := w.receive(jour.ID, 1, "a@example.com")
		w.must(err)
		c := w.client(alice.ID)
		w.exec(`CREATE TABLE backup AS SELECT * FROM envelopes`)
		_, err = w.receive(jour.ID, 1, "b@example.com")
		w.must(err)
		c.changed(rec)
		c.got()
		return restored{w, c, jour, inbox, rec}
	}
	back := func(r restored) {
		r.w.setBack(`UPDATE envelopes e SET rcpt_to = b.rcpt_to, rcpt_text = b.rcpt_text, addr_keys = b.addr_keys, revision = b.revision FROM backup b`)
	}
	newEpoch := func(r restored) { r.w.exec(`UPDATE offline_feed SET epoch = gen_random_uuid()`) }
	rcpts := func(r restored, want ...string) {
		r.w.t.Helper()
		if got := r.c.envelopes[r.rec].RcptTo; !slices.Equal(got, want) {
			r.w.t.Fatalf("the copy has the recipients %v, want %v", got, want)
		}
	}

	t.Run("the same envelope", func(t *testing.T) {
		r := begin(t)
		value := r.c.locs[r.rec].Envelope
		rcpts(r, "a@example.com", "b@example.com")
		back(r)
		newEpoch(r)
		_, err := r.w.receive(r.jour.ID, 1, "c@example.com")
		r.w.must(err)
		r.w.envState = map[string]string{}
		r.c.sync()
		r.c.check()
		rcpts(r, "a@example.com", "c@example.com")
		if r.c.locs[r.rec].Envelope == value {
			t.Fatal("two envelopes with one value")
		}
		r.c.fetched("after the restore", 0, 1)
	})

	t.Run("the location of another message", func(t *testing.T) {
		r := begin(t)
		other := offlineMeta(2)
		back(r)
		r.w.setBack(`UPDATE messages SET sha256 = $1, subject = $2, body_text = $3, message_id = $4, in_reply_to = NULL, reference_ids = '{}', thread_id = NULL, size = 2`,
			other.SHA256, other.Subject, other.BodyText, other.MessageID)
		r.w.setBack(`UPDATE message_locations SET message_sha256 = $1`, other.SHA256)
		r.w.setBack(`UPDATE envelopes SET rcpt_to = '{other@example.com}', rcpt_text = 'other@example.com', revision = 1`)
		newEpoch(r)
		r.w.envState = map[string]string{}
		r.c.sync()
		r.c.check()
		rcpts(r, "other@example.com")
		if len(r.c.texts) != 1 || r.c.text(r.rec).Subject != "subject 2" {
			t.Fatalf("texts %+v", r.c.texts)
		}
	})

	t.Run("between entry and fetch", func(t *testing.T) {
		r := begin(t)
		// The entries of before the restore, the fetch after it.
		ids := store.OfflineIDs{Texts: []int64{r.rec}, Envelopes: []int64{r.rec}}
		other := offlineMeta(2)
		r.w.setBack(`UPDATE messages SET sha256 = $1, subject = $2`, other.SHA256, other.Subject)
		r.w.setBack(`UPDATE message_locations SET message_sha256 = $1`, other.SHA256)
		newEpoch(r)
		r.c.offlineContents = newOfflineContents()
		got := r.c.fetch(ids, 1<<30)
		if len(got.Texts) != 1 || len(got.Envelopes) != 1 {
			t.Fatalf("fetched %+v", got)
		}
		r.c.keep(got)
		if len(r.c.texts) != 0 || len(r.c.envelopes) != 0 {
			t.Fatalf("kept %+v %+v", r.c.texts, r.c.envelopes)
		}
	})

	t.Run("set back in place", func(t *testing.T) {
		r := begin(t)
		back(r)
		r.w.setBack(`UPDATE devices SET feed_xid = '3' WHERE id = $1`, r.c.device)
		_, err := r.w.receive(r.jour.ID, 1, "c@example.com")
		r.w.must(err)
		r.w.envState = map[string]string{}
		r.c.sync()
		r.c.check()
		rcpts(r, "a@example.com", "c@example.com")
		if r.c.resyncs != 1 {
			t.Fatalf("%d resyncs", r.c.resyncs)
		}
		r.c.fetched("after the reset", 0, 1)
	})

	t.Run("snapshot", func(t *testing.T) {
		// The whole volume, epoch included; nobody ran the reset, and the
		// device has to sign in again.
		r := begin(t)
		back(r)
		_, err := r.w.receive(r.jour.ID, 1, "c@example.com")
		r.w.must(err)
		r.w.envState = map[string]string{}
		r.w.save(r.inbox, 2)
		r.c.signIn()
		if len(r.c.locs)+len(r.c.envelopes) != 0 {
			t.Fatalf("shown before the walk: %v", r.c.locs)
		}
		r.c.sync()
		r.c.check()
		rcpts(r, "a@example.com", "c@example.com")
		r.c.fetched("after the new sign-in", 1, 1)
	})
}

// signIn starts again as a new device of the user: it keeps the texts, by
// message and tag, and no location or envelope.
func (c *offlineClient) signIn() {
	c.device, c.cursor = c.w.device(c.user), ""
	c.accounts, c.locs = map[int64]bool{}, map[int64]store.OfflineLocation{}
	c.envelopes = map[int64]store.OfflineEnvelope{}
}

// TestOfflineContentLimits: the records come in the order asked, texts
// first, up to the given bytes of stored length but always one; a location
// named twice counts once; one that is not the user's to copy and one that
// does not exist are not told apart. Counter-proofs: use ViewerScope, or
// Scope.envelopeIDs for the envelopes (the blocked journal's is sent);
// drop the first-record rule of choose; go on after a record that did not
// fit.
func TestOfflineContentLimits(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	strict, err := w.st.CreateGroupWith(w.ctx, "strict", false)
	w.must(err)
	alice, bob := w.userIn("alice", strict.ID), w.userIn("bob", strict.ID)
	_, inbox := w.imap(alice, "mail")
	open, secret := w.journal(alice, "open"), w.journal(alice, "secret")
	shared, sharedBox := w.imap(bob, "shared")
	bobs := w.journal(bob, "bobs")
	big, small, third := w.save(inbox, 1), w.save(inbox, 2), w.save(inbox, 4)
	w.exec(`UPDATE messages SET body_text = repeat('x', 100000) WHERE sha256 = $1`, offlineMeta(1).SHA256)
	receive := func(account int64, n int) int64 {
		id, err := w.receive(account, n, "alice@example.com")
		w.must(err)
		return id
	}
	mine, blocked, address := receive(open.ID, 5), receive(secret.ID, 7), receive(bobs.ID, 8)
	theirs := w.save(sharedBox, 10)
	w.must(w.encrypt(secret.ID, true))
	if _, err := w.st.ShareAccount(w.ctx, w.account(shared.ID).Ref(), alice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.AddAddressAccess(w.ctx, w.account(bobs.ID).Ref(), alice.ID, "alice@example.com", "2000-01-01", ""); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE customer_groups SET no_offline_copies = true WHERE id = $1`, strict.ID)
	device := w.device(alice.ID)
	const unknown = 1 << 40
	ask := func(ids store.OfflineIDs, maxBytes int64) (texts, envelopes []int64, c *store.OfflineContent) {
		t.Helper()
		c, err := w.st.OfflineContent(w.ctx, alice.ID, device, ids, maxBytes)
		w.must(err)
		for _, x := range c.Texts {
			texts = append(texts, x.Location)
		}
		for _, e := range c.Envelopes {
			envelopes = append(envelopes, e.Location)
		}
		return texts, envelopes, c
	}

	everything := []int64{third, blocked, unknown, big, mine, theirs, small, third, address, -1}
	texts, envelopes, c := ask(store.OfflineIDs{Texts: everything, Envelopes: everything}, 1<<30)
	if !slices.Equal(texts, []int64{third, big, mine, small}) || !slices.Equal(envelopes, []int64{mine}) {
		t.Fatalf("texts %v, envelopes %v", texts, envelopes)
	}
	want := store.OfflineIDs{Texts: []int64{blocked, unknown, theirs, address, -1}, Envelopes: []int64{third, blocked, unknown, big, theirs, small, address, -1}}
	if !reflect.DeepEqual(c.NotAvailable, want) || !reflect.DeepEqual(c.OverLimit, store.OfflineIDs{}) {
		t.Fatalf("not available %v, want %v; over the limit %v", c.NotAvailable, want, c.OverLimit)
	}

	for _, tt := range []struct {
		name            string
		ids             store.OfflineIDs
		max             int64
		texts           []int64
		overText, overE []int64
	}{
		{"the first always", store.OfflineIDs{Texts: []int64{big, small}, Envelopes: []int64{mine}}, 1, []int64{big}, []int64{small}, []int64{mine}},
		{"none after one that does not fit", store.OfflineIDs{Texts: []int64{small, big, third}, Envelopes: []int64{mine}}, 50_000, []int64{small}, []int64{big, third}, []int64{mine}},
		{"room for all", store.OfflineIDs{Texts: []int64{small, big, third}}, 110_000, []int64{small, big, third}, nil, nil},
	} {
		texts, _, c := ask(tt.ids, tt.max)
		if !slices.Equal(texts, tt.texts) || !slices.Equal(c.OverLimit.Texts, tt.overText) || !slices.Equal(c.OverLimit.Envelopes, tt.overE) {
			t.Errorf("%s: texts %v, over the limit %v", tt.name, texts, c.OverLimit)
		}
	}

	// The setting off: the same request brings the sealed account's.
	w.exec(`UPDATE customer_groups SET no_offline_copies = false`)
	if texts, envelopes, _ := ask(store.OfflineIDs{Texts: []int64{blocked}, Envelopes: []int64{blocked}}, 1<<30); len(texts)+len(envelopes) != 2 {
		t.Errorf("without the setting: %v %v", texts, envelopes)
	}
}

// TestOfflineFiles: a hash opens nothing by itself. A message is found
// through an account of the scope and in that account's copy; one in a
// blocked account alone is not, one that is also in an own account without
// encryption is, through that account. Counter-proofs: leave the accounts
// out of the query; read the ViewerScope.
func TestOfflineFiles(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	secret, secretBox := w.imap(alice, "secret")
	shared, sharedBox := w.imap(bob, "shared")
	_, privateBox := w.imap(bob, "private")
	w.save(inbox, 1)
	w.save(secretBox, 2) // in the blocked account alone
	w.save(secretBox, 4) // there first, and in the open one
	both := w.save(inbox, 4)
	w.save(sharedBox, 5)
	w.save(privateBox, 7)
	w.must(w.encrypt(secret.ID, true))
	if _, err := w.st.ShareAccount(w.ctx, w.account(shared.ID).Ref(), alice.ID); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE customer_groups SET no_offline_copies = true`)
	device := w.device(alice.ID)
	var shas []string
	for _, n := range []int{1, 2, 4, 5, 7, 99} {
		shas = append(shas, offlineMeta(n).SHA256)
	}
	files, err := w.st.OfflineFiles(w.ctx, alice.ID, device, shas)
	w.must(err)
	k := w.copyOf(both)
	own, _ := accountStore(t, w.c, secret.ID)
	if f := files[k.SHA256]; len(files) != 2 || f.AccountID != mail.ID || f.Store != k.Store || k.Store == own || f.Size != 4 || files[shas[0]].AccountID != mail.ID {
		t.Fatalf("files %+v, want messages 1 and 4 through account %d in store %d", files, mail.ID, k.Store)
	}
	w.exec(`UPDATE customer_groups SET no_offline_copies = false`)
	files, err = w.st.OfflineFiles(w.ctx, alice.ID, device, shas)
	w.must(err)
	if f := files[shas[1]]; len(files) != 3 || f.AccountID != secret.ID || f.Store != own {
		t.Fatalf("without the setting: %+v", files)
	}
}

// TestOfflineFetchDevice: a device that was revoked, expired, or whose
// user was locked while the request waited gets nothing, and neither does
// one of another user or without the offline copy. Counter-proof: drop
// OfflineDeviceLive from offlineFetch.
func TestOfflineFetchDevice(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	_, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	device := w.device(alice.ID)
	fetch := func(device int64) error {
		_, err := w.st.OfflineContent(w.ctx, alice.ID, device, store.OfflineIDs{Texts: []int64{loc}}, 1<<20)
		_, err2 := w.st.OfflineFiles(w.ctx, alice.ID, device, []string{offlineMeta(1).SHA256})
		if !errors.Is(err2, err) {
			t.Fatalf("texts %v, files %v", err, err2)
		}
		return err
	}
	w.must(fetch(device))
	if err := fetch(w.device(bob.ID)); !errors.Is(err, store.ErrOfflineDevice) {
		t.Errorf("another user's device: %v", err)
	}
	for _, c := range []struct{ name, change, undo string }{
		{"revoked", `UPDATE devices SET revoked_at = now(), revoke_reason = 'user'`, `UPDATE devices SET revoked_at = NULL, revoke_reason = NULL`},
		{"expired", `UPDATE devices SET created_at = now() - interval '1 day', refresh_expires_at = now() - interval '1 second'`, `UPDATE devices SET refresh_expires_at = now() + interval '1 day'`},
		{"no offline copy", `UPDATE devices SET offline_copy = false`, `UPDATE devices SET offline_copy = true`},
		{"user locked", `UPDATE users SET locked_at = now()`, `UPDATE users SET locked_at = NULL`},
	} {
		w.exec(c.change)
		if err := fetch(device); !errors.Is(err, store.ErrOfflineDevice) {
			t.Errorf("%s: %v", c.name, err)
		}
		w.exec(c.undo)
		w.must(fetch(device))
	}
}
