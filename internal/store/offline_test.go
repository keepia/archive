package store_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// What reaches an offline copy (#245, part 1): every event that changes
// what a device keeps, one test per row of the event table in
// docs/development/architecture.md, "Offline copies: the change log", and
// the same events in random order.

// separate settles every row an account's own store holds, as the job
// store_separate does; jobs of the messages would hold rows back.
func (w *offlineWorld) separate(account int64) error {
	if _, err := w.c.Exec(w.ctx, `DELETE FROM jobs WHERE message_sha256 IS NOT NULL`); err != nil {
		return err
	}
	own, _ := accountStore(w.t, w.c, account)
	var sep int64
	if s, err := w.st.SeparationOf(w.ctx, own); err == nil && s != nil {
		sep = s.ID
	}
	for after := ""; ; {
		hs, err := w.st.HoldingsOf(w.ctx, own, after, 100)
		if err != nil || len(hs) == 0 {
			return err
		}
		for _, h := range hs {
			after = h.Row.SHA256
			if err := w.settle(h.Row, store.SettleMode{Separate: own, Separation: sep}); err != nil {
				return err
			}
		}
	}
}

func (w *offlineWorld) settle(k store.MessageKey, mode store.SettleMode) error {
	holders, err := w.st.RowHolders(w.ctx, k)
	if err != nil {
		return err
	}
	paths := map[int64]string{}
	for _, h := range append(holders, mode.Separate, k.Store) {
		paths[h] = fmt.Sprintf("s%d/%s", h, k.SHA256)
	}
	_, err = w.st.SettleRow(w.ctx, k, mode, paths, func(int64) bool { return true }, 0)
	return err
}

// split settles the rows that several stores share in store 0.
func (w *offlineWorld) split() error {
	if _, err := w.c.Exec(w.ctx, `DELETE FROM jobs WHERE message_sha256 IS NOT NULL`); err != nil {
		return err
	}
	rows, err := w.st.SplitRows(w.ctx, 0, 1000)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := w.settle(r.Key, store.SettleMode{}); err != nil {
			return err
		}
	}
	return nil
}

// allowEncryption gives the archive a content key and encryption at rest.
func (w *offlineWorld) allowEncryption() {
	w.t.Helper()
	w.exec(`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, $1)`, make([]byte, 60))
	w.exec(`INSERT INTO blob_encryption (state, generation, keyring, keyring_id, keyring_generation, current_key)
		VALUES ('on', 1, '\x00', repeat('0', 32), 1, 1)`)
	w.st.SetContentKeys(storetest.ContentKeys(w.t))
}

// encrypt switches an account's content encryption and converts its rows.
func (w *offlineWorld) encrypt(account int64, on bool) error {
	if _, err := w.st.SwitchContentEncryption(w.ctx, account, on, nil); err != nil {
		return err
	}
	if on {
		if err := w.separate(account); err != nil {
			return err
		}
	}
	return w.convert(account)
}

func (w *offlineWorld) convert(account int64) error {
	own, _ := accountStore(w.t, w.c, account)
	st, err := w.st.AccountContentState(w.ctx, account)
	if err != nil {
		return err
	}
	for after := ""; ; {
		b, err := w.st.ConvertContent(w.ctx, account, own, st.State, after, 0, 0)
		if err != nil {
			return err
		}
		if b.End {
			break
		}
		after = b.Next
	}
	_, _, err = w.st.FinishContentCrypt(w.ctx, account)
	return err
}

// purge removes an account and deletes its mail.
func (w *offlineWorld) purge(account int64) error {
	if a := w.account(account); a.RemovedAt == nil {
		if _, err := w.st.DeleteOrRemoveAccount(w.ctx, a.Ref()); err != nil {
			return err
		}
	}
	p, err := w.st.PurgePreview(w.ctx, account)
	if err != nil {
		return err
	}
	run, err := w.st.ConfirmPurge(w.ctx, w.account(account).Ref(), p.Deleted, nil)
	if err != nil {
		return err
	}
	for {
		res, err := w.st.PurgeBatch(w.ctx, run.ID, 2, 0)
		if err != nil {
			return err
		}
		if res.Done {
			break
		}
	}
	_, err = w.st.FinishPurge(w.ctx, run.ID)
	return err
}

// retention deletes what the rules allow.
func (w *offlineWorld) retention() (int, error) {
	run, err := w.st.ProposeDeletion(w.ctx, nil)
	if err != nil {
		return 0, err
	}
	keys, err := w.st.PendingCandidates(w.ctx, run.ID, store.MessageKey{}, 1000)
	if err != nil {
		return 0, err
	}
	if err := w.st.ConfirmDeletionRun(w.ctx, run.ID, nil); err != nil {
		return 0, err
	}
	n, _, err := w.st.DeleteBatch(w.ctx, run.ID, keys, 0)
	if err != nil {
		return 0, err
	}
	return n, w.st.FinishDeletionRun(w.ctx, run.ID)
}

func pdf(part int, status, text string) store.AttachmentText {
	return store.AttachmentText{Part: part, Filename: "a.pdf", Status: status, Text: text, PDF: true}
}

// TestOfflineSharesUnseen: a share, its end and access by address change
// nothing on the reader's device, and the entries of the shared account
// never reach it. Counter-proof: scope(…, true) in offlineScope.
func TestOfflineSharesUnseen(t *testing.T) {
	w := newOfflineWorld(t)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	jour := w.journal(alice, "journal")
	_, bobBox := w.imap(bob, "own")
	own := w.save(bobBox, 1)
	w.save(inbox, 1)
	reader, owner := w.client(bob.ID), w.client(alice.ID)

	if _, err := w.st.ShareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.AddAddressAccess(w.ctx, w.account(jour.ID).Ref(), bob.ID, "bob@example.com", "2000-01-01", ""); err != nil {
		t.Fatal(err)
	}
	reader.unchanged()
	loc := w.save(inbox, 2)
	rec, err := w.receive(jour.ID, 4, "bob@example.com")
	w.must(err)
	reader.unchanged()
	owner.changed(loc, rec)
	if _, err := w.feed.Walk(w.ctx, bob.ID, reader.device, mail.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a walk of the shared account: %v", err)
	}
	w.must(w.st.UnshareAccount(w.ctx, w.account(mail.ID).Ref(), bob.ID))
	reader.unchanged()
	if len(reader.locs) != 1 || reader.locs[own].ID != own {
		t.Fatalf("the reader has %v", reader.locs)
	}
}

// TestOfflineAccountEvents: an account that is moved, adopted, removed or
// purged, a user that changes the group, and the setting "no offline
// copies". Counter-proofs: leave the user's group out of
// OfflineBlockedAccounts (the blocked account stays); drop the DELETE
// trigger of the locations (the purge leaves them).
func TestOfflineAccountEvents(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	strict, err := w.st.CreateGroupWith(w.ctx, "strict", false)
	w.must(err)
	w.exec(`UPDATE customer_groups SET no_offline_copies = true WHERE id = $1`, strict.ID)
	alice, bob := w.user("alice"), w.user("bob")
	mail, inbox := w.imap(alice, "mail")
	_, workBox := w.imap(alice, "work")
	bobMail, bobBox := w.imap(bob, "bobs")
	loc, twice := w.save(inbox, 1), w.save(workBox, 1)
	bobLoc := w.save(bobBox, 3)
	a, b := w.client(alice.ID), w.client(bob.ID)
	has := func(c *offlineClient, account int64) bool { return c.accounts[account] }

	t.Run("moved to another owner", func(t *testing.T) {
		w.must(w.st.SetAccountOwner(w.ctx, w.account(mail.ID).Ref(), bob.ID, false))
		a.next()
		b.next()
		a.check()
		b.check()
		if has(a, mail.ID) || !has(b, mail.ID) || b.locs[loc].ID != loc {
			t.Fatalf("alice has %v, bob %v", a.accounts, b.accounts)
		}
		// The same message in another own account stays.
		if a.locs[twice].ID != twice {
			t.Fatal("the message in the other account went")
		}
	})
	t.Run("removed", func(t *testing.T) {
		_, err := w.st.DeleteOrRemoveAccount(w.ctx, w.account(mail.ID).Ref())
		w.must(err)
		p := b.next()
		b.check()
		i := slices.IndexFunc(p.Scope.Accounts, func(s store.ScopeAccount) bool { return s.ID == mail.ID })
		if i < 0 || !p.Scope.Accounts[i].Removed || b.locs[loc].ID != loc {
			t.Fatalf("after the removal: %+v", p.Scope.Accounts)
		}
	})
	t.Run("purged", func(t *testing.T) {
		w.must(w.purge(mail.ID))
		b.next()
		b.check()
		if has(b, mail.ID) || b.locs[loc].ID != 0 {
			t.Fatal("the purged account is still there")
		}
		// The entry of the deletion itself: a cursor from before it, with
		// the account still in the scope, gets a removal.
		if n := w.str(`SELECT count(*) FROM offline_changes WHERE account_id = $1 AND location_id = $2`, mail.ID, loc); n != "2" {
			t.Fatalf("%s entries of the purged location, want its insert and its removal", n)
		}
	})
	t.Run("user moved to a group without offline copies", func(t *testing.T) {
		w.must(w.encrypt(bobMail.ID, true))
		b.next()
		b.check()
		if !has(b, bobMail.ID) {
			t.Fatal("the encrypted account is blocked without the setting")
		}
		_, err := w.st.SetUserGroup(w.ctx, bob.ID, strict.ID)
		w.must(err)
		b.next()
		b.check()
		if has(b, bobMail.ID) || len(b.locs) != 0 {
			t.Fatalf("the encrypted account in the strict group: %v %v", b.accounts, b.locs)
		}
		if _, err := w.feed.Walk(w.ctx, bob.ID, b.device, bobMail.ID, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a walk of the blocked account: %v", err)
		}
	})
	t.Run("content encryption off in that group", func(t *testing.T) {
		if _, err := w.st.SwitchContentEncryption(w.ctx, bobMail.ID, false, nil); err != nil {
			t.Fatal(err)
		}
		b.next()
		if has(b, bobMail.ID) {
			t.Fatal("an account that is still being decrypted counts as encrypted")
		}
		w.must(w.convert(bobMail.ID))
		b.next()
		b.check()
		if !has(b, bobMail.ID) || b.locs[bobLoc].ID != bobLoc {
			t.Fatal("the decrypted account is still blocked")
		}
	})
}

// TestGroupNoOfflineCopies (pklnx/archivum#247): SetGroupEncryption with
// GroupNoOfflineCopies takes the group's accounts out of the OfflineScope
// while their content encryption is enabling, on or disabling, and only
// those: an account that is off stays, and so does an encrypted one of
// another group. It is off for a new group, needs no content key, changes
// neither default nor lock and is audited as group.encryption, an
// unchanged value not. ViewerScope still has the accounts: they stay
// readable online. Counter-proofs: write encryption_locked instead of
// no_offline_copies in SetGroupNoOfflineCopies, or read c.From from the
// lock: at "unchanged"; leave enabling or disabling out of
// OfflineBlockedAccounts: at that state; leave the setting out of it: at
// "on, allowed"; leave the setting out of ListGroups or groupFromDB: at
// "listed group" or "group".
func TestGroupNoOfflineCopies(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	g, err := w.st.CreateGroupWith(w.ctx, "strict", false)
	w.must(err)
	if g.NoOfflineCopies {
		t.Fatal("a new group rules out offline copies")
	}
	bob, carol := w.userIn("bob", g.ID), w.user("carol")
	plain, _ := w.imap(bob, "plain")
	secret, _ := w.imap(bob, "secret")
	other, _ := w.imap(carol, "other")
	w.must(w.encrypt(other.ID, true))

	set := func(on bool) store.GroupEncryptionChange {
		t.Helper()
		c, err := w.st.SetGroupEncryption(store.WithAudit(w.ctx, store.TargetedEntry(store.ActorCLI, "group.encryption")), g.ID, store.GroupNoOfflineCopies, on, nil)
		w.must(err)
		return c
	}
	offline := func(what string, user int64, want ...int64) {
		t.Helper()
		sc, err := w.st.OfflineScope(w.ctx, user)
		w.must(err)
		var got []int64
		for _, a := range sc.Accounts {
			got = append(got, a.ID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: offline accounts %v, want %v", what, got, want)
		}
	}
	state := func(want string) {
		t.Helper()
		if got := w.str(`SELECT content_encryption FROM accounts WHERE id = $1`, secret.ID); got != want {
			t.Fatalf("state %s, want %s", got, want)
		}
	}

	if c := set(true); !c.Changed || c.From || !c.To || c.Group != "strict" || c.KeyCreated {
		t.Fatalf("change: %+v", c)
	}
	if c := set(true); c.Changed || !c.From {
		t.Fatalf("unchanged: %+v", c)
	}
	offline("off", bob.ID, plain.ID, secret.ID)
	_, err = w.st.SwitchContentEncryption(w.ctx, secret.ID, true, nil)
	w.must(err)
	state(store.ContentEnabling)
	offline("enabling", bob.ID, plain.ID)
	w.must(w.convert(secret.ID))
	state(store.ContentOn)
	offline("on, blocked", bob.ID, plain.ID)
	online, err := w.st.ViewerScope(w.ctx, bob.ID)
	w.must(err)
	if len(online.Accounts) != 2 {
		t.Fatalf("online accounts: %+v", online.Accounts)
	}
	if c := set(false); !c.Changed || !c.From || c.To {
		t.Fatalf("change back: %+v", c)
	}
	offline("on, allowed", bob.ID, plain.ID, secret.ID)
	set(true)
	_, err = w.st.SwitchContentEncryption(w.ctx, secret.ID, false, nil)
	w.must(err)
	state(store.ContentDisabling)
	offline("disabling", bob.ID, plain.ID)
	w.must(w.convert(secret.ID))
	state(store.ContentOff)
	offline("off again", bob.ID, plain.ID, secret.ID)
	offline("another group", carol.ID, other.ID)

	groups, err := w.st.ListGroups(w.ctx)
	w.must(err)
	for _, x := range groups {
		if x.NoOfflineCopies != (x.ID == g.ID) || x.EncryptionDefault || x.EncryptionLocked {
			t.Fatalf("listed group: %+v", x)
		}
	}
	if got, err := w.st.GetGroup(w.ctx, g.ID); err != nil || !got.NoOfflineCopies {
		t.Fatalf("group: %+v %v", got, err)
	}
	if _, err := w.st.SetGroupEncryption(w.ctx, 1<<40, store.GroupNoOfflineCopies, true, nil); !errors.Is(err, store.ErrUnknownGroup) {
		t.Fatalf("unknown group: %v", err)
	}
	var audit []string
	for _, r := range auditRows(t, w.c) {
		if r.Action == "group.encryption" {
			audit = append(audit, r.Details["setting"].(string)+":"+boolText(r.Details["from"])+">"+boolText(r.Details["to"]))
		}
	}
	if want := []string{"no_offline_copies:off>on", "no_offline_copies:on>off", "no_offline_copies:off>on"}; !slices.Equal(audit, want) {
		t.Fatalf("audit: %v, want %v", audit, want)
	}
}

// TestOfflineAdoptedAccount: the first user of an archive takes over the
// accounts without an owner.
func TestOfflineAdoptedAccount(t *testing.T) {
	w := newOfflineWorld(t)
	imp := &store.Account{Kind: store.KindImport, Name: "imp"}
	w.must(w.st.CreateAccount(w.ctx, imp))
	loc := w.save(w.folder(imp.ID, "INBOX"), 1)
	c := w.client(w.user("alice").ID)
	c.check()
	if !c.accounts[imp.ID] || c.locs[loc].ID != loc {
		t.Fatalf("the adopted account is missing: %v", c.accounts)
	}
}

// TestOfflineLocationEvents: what happens to the locations of an account
// that stays. Counter-proofs: drop the INSERT, UPDATE or DELETE trigger
// of message_locations, or that of envelopes; add last_seen_at to the
// WHEN of the UPDATE (a message fetched again logs).
func TestOfflineLocationEvents(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	c := w.client(alice.ID)
	reconcile := func(uids []int64, flags []string) {
		t.Helper()
		_, err := w.st.ReconcileFolder(w.ctx, inbox.ID, inbox.UIDValidity, uids, flags)
		w.must(err)
	}

	one, two := w.save(inbox, 1), w.save(inbox, 2)
	c.changed(one, two)
	u1, u2 := int64(c.locs[one].UID), int64(c.locs[two].UID)
	reconcile([]int64{u1, u2}, []string{"", ""})
	c.unchanged()
	// Fetched again under its UID: last_seen_at alone changes.
	w.uid--
	if id := w.save(inbox, 2); id != two {
		t.Fatalf("location %d, want %d again", id, two)
	}
	c.unchanged()
	reconcile([]int64{u1, u2}, []string{`\Seen`, ""})
	c.changed(one)
	// Gone on the server, and back.
	reconcile([]int64{u2}, []string{""})
	c.changed(one)
	if c.locs[one].GoneAt == nil {
		t.Fatal("not gone")
	}
	reconcile([]int64{u1, u2}, []string{`\Seen`, ""})
	c.changed(one)
	_, err := w.st.MarkFolderVanished(w.ctx, inbox.ID)
	w.must(err)
	c.changed(one, two)
	// A new UIDVALIDITY: new locations beside the old ones.
	w.must(w.st.ResetFolder(w.ctx, inbox.ID, 2))
	inbox.UIDValidity = 2
	again := w.save(inbox, 1)
	c.changed(again)
	// The message the client has already, in another folder.
	third := w.save(w.folder(mail.ID, "Archive"), 1)
	c.changed(third)

	jour := w.journal(alice, "journal")
	rec, err := w.receive(jour.ID, 1, "a@example.com")
	w.must(err)
	c.next() // the new account is walked
	c.check()
	env := c.locs[rec].Envelope
	if env == "" || c.locs[one].Envelope != "" {
		t.Fatalf("envelopes %q and %q", env, c.locs[one].Envelope)
	}
	if again, err := w.receive(jour.ID, 1, "b@example.com"); err != nil || again != rec {
		t.Fatalf("recipient added: %d %v", again, err)
	}
	c.changed(rec)
	if c.locs[rec].Envelope == env {
		t.Fatal("the envelope value stayed after a new recipient")
	}
	if _, err := w.receive(jour.ID, 1, "b@example.com"); err != nil {
		t.Fatal(err)
	}
	c.unchanged()
	// The derived columns are not an envelope's content.
	w.exec(`UPDATE envelopes SET addr_keys = addr_keys WHERE location_id = $1`, rec)
	c.unchanged()

	// Retention, down to the last visible location of a message.
	if _, err := w.st.AddRetentionRule(w.ctx, store.NewRetentionRule{AccountID: jour.ID, Folder: "", Years: 1}); err != nil {
		t.Fatal(err)
	}
	last, err := w.receive(jour.ID, 5, "a@example.com")
	w.must(err)
	c.changed(last)
	n, err := w.retention()
	if err != nil {
		t.Fatal(err)
	}
	p := c.next()
	c.check()
	if n == 0 || !slices.Contains(p.Removed, last) {
		t.Fatalf("%d deleted, removals %v, want %d in them", n, p.Removed, last)
	}
	// A hold is not in the feed.
	if _, err := w.st.AddLegalHold(w.ctx, store.NewLegalHold{Name: "h", OwnerID: &alice.ID}); err != nil {
		t.Fatal(err)
	}
	c.unchanged()
}

// TestOfflineFillEvents: filled mail of a journal account, and the
// conversion of a fill from before #112, which moves its locations.
func TestOfflineFillEvents(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	jour := w.journal(alice, "journal")
	fill := newFill(jour, "alice@example.com")
	w.must(w.st.CreateFill(w.ctx, fill, seal))
	w.exec("UPDATE smtp_fills SET folder_prefix = 'alice' WHERE id = $1", fill.ID)
	c := w.client(alice.ID)
	fill, err := w.st.GetFill(w.ctx, fill.ID)
	w.must(err)
	box, err := w.st.FillFolder(w.ctx, fill, "INBOX")
	w.must(err)
	box.LastUID = 40
	saveFilled(t, w.st, box, receivedMeta(10), receivedMeta(11))
	c.next()
	c.check()
	if len(c.locs) != 2 {
		t.Fatalf("filled locations: %v", c.locs)
	}
	w.must(w.st.FinishFill(w.ctx, fill.ID, store.FillOK, ""))
	w.must(w.st.SetFillRecurring(w.ctx, fill.ID, nil, nil, seal))
	fill, err = w.st.GetFill(w.ctx, fill.ID)
	w.must(err)
	if n, err := w.st.ConvertLegacyFill(w.ctx, fill); err != nil || n != 2 {
		t.Fatalf("converted %d %v", n, err)
	}
	if p := c.next(); len(p.Locations)+len(p.Removed) == 0 {
		t.Fatal("no entries of the conversion")
	}
	c.check()
}

// TestOfflineTextTags: the tag changes with every version its text is
// made of, only for the locations that show it, and stays over a store
// split and a switch of content encryption. Counter-proofs: drop the
// trigger of messages, of attachment_index_state, or one of
// attachment_texts; join kind 3 to every location; leave
// attachment_text_ok, or created_at of a message without a date, out of
// the tag.
func TestOfflineTextTags(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	w.allowEncryption()
	alice := w.user("alice")
	mail, inbox := w.imap(alice, "mail")
	work, workBox := w.imap(alice, "work")
	c := w.client(alice.ID)

	one := w.save(inbox, 1)
	c.changed(one)
	k, plain := w.copyOf(one), c.locs[one].Text
	w.must(w.extract(k, pdf(1, "no_text", ""), pdf(2, "ok", "Rechnung")))
	c.changed(one)
	withText := c.locs[one].Text
	if withText == plain {
		t.Fatal("the tag stayed after the attachment text")
	}
	// A second location of the copy that does not show the text: the tag
	// of before, and no entries about the text.
	two := w.save(workBox, 1)
	w.exec(`UPDATE message_locations SET attachment_text_ok = false WHERE id = $1`, two)
	c.changed(two)
	if c.locs[two].Text != plain {
		t.Fatal("a location without attachment text has the tag with it")
	}
	ocr, err := w.st.AttachmentOCRPending(w.ctx, k)
	w.must(err)
	if ok, err := w.st.SaveAttachmentOCR(w.ctx, k, ocr, []store.AttachmentText{pdf(1, "ok", "erkannt")}); err != nil || !ok {
		t.Fatalf("OCR: %v %v", ok, err)
	}
	c.changed(one)
	afterOCR := c.locs[one].Text
	if afterOCR == withText {
		t.Fatal("the tag stayed after OCR")
	}
	w.exec(`UPDATE attachment_index_state SET version = version + 1 WHERE message_sha256 = $1`, k.SHA256)
	c.changed(one)
	w.exec(`UPDATE attachment_index_state SET version = version - 1 WHERE message_sha256 = $1`, k.SHA256)
	c.changed(one)
	w.exec(`DELETE FROM attachment_texts WHERE message_sha256 = $1 AND part_index = 2`, k.SHA256)
	c.changed(one)
	if c.locs[one].Text == afterOCR {
		t.Fatal("the tag stayed after a text went")
	}
	// Released for the second location.
	w.exec(`UPDATE message_locations SET attachment_text_ok = true WHERE id = $1`, two)
	c.changed(two)
	if c.locs[two].Text != c.locs[one].Text {
		t.Fatal("two tags of one text")
	}
	// The body extracted again concerns both.
	w.exec(`UPDATE messages SET index_version = 1 WHERE sha256 = $1`, k.SHA256)
	c.changed(one, two)
	low := c.locs[one].Text
	w.must(w.reindex(k))
	c.changed(one, two)
	if c.locs[one].Text == low {
		t.Fatal("the tag stayed after a new extraction")
	}
	// A store split, then sealed and opened again: the same tag.
	undated := w.save(workBox, 3)
	c.changed(undated)
	tags := []string{c.locs[one].Text, c.locs[two].Text, c.locs[undated].Text}
	same := func(what string) {
		t.Helper()
		c.next()
		c.check()
		if got := []string{c.locs[one].Text, c.locs[two].Text, c.locs[undated].Text}; !slices.Equal(got, tags) {
			t.Fatalf("%s: tags %v, want %v", what, got, tags)
		}
	}
	w.must(w.encrypt(work.ID, true))
	if a, b := w.copyOf(one), w.copyOf(two); a.Store == b.Store {
		t.Fatalf("both locations are in store %d", a.Store)
	}
	same("separated and sealed")
	w.must(w.encrypt(work.ID, false))
	same("opened again")
	w.exec(`UPDATE messages SET crypt_version = crypt_version WHERE sha256 = $1`, k.SHA256)
	c.unchanged()

	// The same message without a date, stored apart in two stores: its
	// sort date is that of the copy, so the tags differ.
	apart := w.save(inbox, 3)
	c.changed(apart)
	if w.copyOf(apart) == w.copyOf(undated) || c.locs[apart].Text == c.locs[undated].Text {
		t.Fatal("two copies without a date share a tag")
	}

	// A location that shows attachment text already, as one whose message
	// counted as one without an attachment: only the rows tell of the text.
	shown := w.save(inbox, 5)
	w.exec(`UPDATE message_locations SET attachment_text_ok = true WHERE id = $1`, shown)
	c.changed(shown)
	before := c.locs[shown].Text
	w.must(w.extract(w.copyOf(shown), pdf(1, "ok", "Rechnung")))
	c.changed(shown)
	if c.locs[shown].Text == before {
		t.Fatal("the tag stayed after the first attachment text")
	}
	_ = mail
}

// TestOfflineSwitchEnvelopes: a switch of content encryption gives an
// envelope another value, as its sealed form changed. Counter-proof: drop
// the trigger of envelopes.revision.
func TestOfflineSwitchEnvelopes(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	alice := w.user("alice")
	jour := w.journal(alice, "journal")
	rec, err := w.receive(jour.ID, 1, "a@example.com")
	w.must(err)
	c := w.client(alice.ID)
	seen := []string{c.locs[rec].Envelope}
	for _, on := range []bool{true, false, true} {
		w.must(w.encrypt(jour.ID, on))
		c.next()
		c.check()
		if v := c.locs[rec].Envelope; slices.Contains(seen, v) {
			t.Fatalf("switched to %v: the envelope value %s again", on, v)
		} else {
			seen = append(seen, v)
		}
	}
}

// TestOfflineSplit: the split of store 0 after an upgrade, and entries of
// text in store 0 and in the store an account was separated from, while
// they still hold its mail. Counter-proofs: leave store 0 or
// store_separations out of OfflineStores.
func TestOfflineSplit(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice, bob := w.user("alice"), w.user("bob")
	other, err := w.st.CreateGroupWith(w.ctx, "other", false)
	w.must(err)
	carol := w.userIn("carol", other.ID)
	mail, inbox := w.imap(alice, "mail")
	_, bobBox := w.imap(bob, "bobs")
	_, carolBox := w.imap(carol, "carols")
	one := w.save(inbox, 1)
	w.save(bobBox, 1)
	third := w.save(carolBox, 1)
	storetest.Upgraded(t, w.url)
	c, cc := w.client(alice.ID), w.client(carol.ID)
	if k := w.copyOf(one); k.Store != 0 || w.copyOf(third) != k {
		t.Fatalf("not in store 0: %v", k)
	}
	w.must(w.reindex(w.copyOf(one)))
	c.changed(one)
	cc.changed(third)
	w.must(w.split())
	c.next()
	c.check()
	cc.next()
	cc.check()
	two := w.save(inbox, 2)
	w.save(bobBox, 2)
	c.changed(two)
	// Separated, with its rows still in the group's store.
	if _, err := w.st.SwitchStore(w.ctx, mail.ID, store.SwitchSeparate); err != nil {
		t.Fatal(err)
	}
	if own, _ := accountStore(t, w.c, mail.ID); w.copyOf(two).Store == own {
		t.Fatal("the row has moved already")
	}
	w.must(w.reindex(w.copyOf(two)))
	c.changed(two)
	w.must(w.separate(mail.ID))
	c.next()
	c.check()
	c.unchanged()
}

// TestOfflineCascade: a message row that changes its store takes its
// locations along by ON UPDATE CASCADE, which fires the location trigger.
// Counter-proof: leave store_id out of the trigger's WHEN.
func TestOfflineCascade(t *testing.T) {
	w := newOfflineWorld(t)
	w.allowEncryption()
	alice := w.user("alice")
	a, inbox := w.imap(alice, "mail")
	loc := w.save(inbox, 1)
	storetest.Upgraded(t, w.url)
	c := w.client(alice.ID)
	own, _ := accountStore(t, w.c, a.ID)
	if _, err := w.st.SwitchContentEncryption(w.ctx, a.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	w.exec(`DELETE FROM jobs WHERE message_sha256 IS NOT NULL`)
	w.must(w.settle(w.copyOf(loc), store.SettleMode{Encrypt: own}))
	if n := w.str(`SELECT count(*) FROM offline_changes WHERE location_id = $1 AND account_id = $2`, loc, a.ID); w.copyOf(loc).Store != own || n != "2" {
		t.Fatalf("store %d, %s entries; want store %d and those of the insert and the move", w.copyOf(loc).Store, n, own)
	}
	c.changed(loc)
}

// TestOfflineTriggersRefuse: a location whose account cannot be resolved
// fails its statement; a folder change between accounts is logged for
// both.
func TestOfflineTriggersRefuse(t *testing.T) {
	w := newOfflineWorld(t)
	storetest.Deduplicate(t, w.st)
	alice := w.user("alice")
	a, inbox := w.imap(alice, "mail")
	b, workBox := w.imap(alice, "work")
	loc := w.save(inbox, 1)
	w.exec(`DELETE FROM offline_changes`)
	w.exec(`UPDATE message_locations SET folder_id = $2 WHERE id = $1`, loc, workBox.ID)
	if got := w.str(`SELECT string_agg(account_id::text, ',' ORDER BY account_id) FROM offline_changes WHERE location_id = $1`, loc); got != fmt.Sprintf("%d,%d", a.ID, b.ID) {
		t.Fatalf("logged for %s, want both accounts", got)
	}
	tx, err := w.c.Begin(w.ctx)
	w.must(err)
	defer func() { _ = tx.Rollback(w.ctx) }()
	for _, q := range []string{`ALTER TABLE message_locations DISABLE TRIGGER USER`,
		`ALTER TABLE message_locations ENABLE TRIGGER message_locations_offline_update`,
		`ALTER TABLE message_locations DROP CONSTRAINT message_locations_folder_id_fkey`} {
		if _, err := tx.Exec(w.ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(w.ctx, `UPDATE message_locations SET folder_id = 999999 WHERE id = $1`, loc); sqlStateOf(err) != "23514" {
		t.Fatalf("a location without an account: %v, want the check of offline_changes", err)
	}
}

// TestOfflineRandom runs every changing operation in random order over
// users, groups and stores, encrypted accounts included, and compares the
// copies with a fresh walk and the database. The seed is in the name of a
// failing test; OFFLINE_SEEDS=from-to runs others. Every operation must
// have succeeded once in all seeds together. Counter-proofs: each trigger
// dropped in turn, and those named at the tests above.
func TestOfflineRandom(t *testing.T) {
	from, to := 1, 4
	if s := os.Getenv("OFFLINE_SEEDS"); s != "" {
		if _, err := fmt.Sscanf(s, "%d-%d", &from, &to); err != nil {
			t.Fatal(err)
		}
	}
	done := map[string]int{}
	var last string
	for seed := from; seed <= to; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) { last = offlineRandom(t, uint64(seed), done) }) //nolint:gosec // small
	}
	for op, n := range done {
		if n == 0 {
			t.Errorf("%s never ran; the last refusals: %s", op, last)
		}
	}
	t.Logf("ran %v", done)
}

// offlineRandom counts in done what ran and returns the last refusals.
func offlineRandom(t *testing.T, seed uint64, done map[string]int) string {
	r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a repeatable sequence
	w := newOfflineWorld(t)
	w.allowEncryption()
	storetest.Deduplicate(t, w.st)
	other, err := w.st.CreateGroupWith(w.ctx, "other", false)
	w.must(err)
	def, err := w.st.GetGroupByName(w.ctx, "Default")
	w.must(err)
	groups := []int64{def.ID, other.ID}
	users := []*store.User{w.user("alice"), w.user("bob"), w.userIn("carol", other.ID)}
	var folders []*store.Folder
	var journals, all []int64
	addAccounts := func(u *store.User, n int) {
		a, fo := w.imap(u, fmt.Sprintf("mail%d", n))
		folders = append(folders, fo, w.folder(a.ID, "Archive"))
		j := w.journal(u, fmt.Sprintf("journal%d", n))
		journals, all = append(journals, j.ID), append(all, a.ID, j.ID)
	}
	for i, u := range users {
		addAccounts(u, i)
	}
	for i := range 12 {
		w.save(folders[i%len(folders)], i%5)
	}
	storetest.Upgraded(t, w.url)
	w.feed.SetLimits(4, 6)
	// One device without the scope annotate, and one with it per user.
	clients := []*offlineClient{w.client(users[0].ID)}
	for _, u := range users {
		clients = append(clients, w.annotating(u.ID))
	}

	pick := func(ids []int64) int64 { return ids[r.IntN(len(ids))] }
	someUser := func() *store.User { return users[r.IntN(len(users))] }
	// Any location of the archive, 0 without one.
	location := func() int64 {
		id, err := strconv.ParseInt(w.str(`SELECT coalesce((SELECT id FROM message_locations ORDER BY md5(id::text || $1) LIMIT 1), 0)`,
			strconv.Itoa(r.IntN(1000))), 10, 64)
		w.must(err)
		return id
	}
	errNone := errors.New("nothing to do")
	onCopy := func(fn func(k store.MessageKey) error) func() error {
		return func() error {
			l := location()
			if l == 0 {
				return errNone
			}
			return fn(w.copyOf(l))
		}
	}
	ops := []struct {
		name string
		run  func() error
	}{
		{"save", func() error { _, err := w.trySave(folders[r.IntN(len(folders))], r.IntN(20)); return err }},
		{"receive", func() error {
			_, err := w.receive(pick(journals), r.IntN(20), fmt.Sprintf("u%d@example.com", r.IntN(4)))
			return err
		}},
		{"reconcile", func() error {
			fo := folders[r.IntN(len(folders))]
			rows, err := w.c.Query(w.ctx, `SELECT uid FROM message_locations WHERE folder_id = $1 AND uidvalidity = $2`, fo.ID, int64(fo.UIDValidity))
			if err != nil {
				return err
			}
			var uids []int64
			var flags []string
			for rows.Next() {
				var u int64
				if err := rows.Scan(&u); err != nil {
					return err
				}
				if r.IntN(4) > 0 {
					uids, flags = append(uids, u), append(flags, []string{"", `\Seen`, `\Seen \Flagged`}[r.IntN(3)])
				}
			}
			_, err = w.st.ReconcileFolder(w.ctx, fo.ID, fo.UIDValidity, uids, flags)
			return err
		}},
		{"vanish", func() error { _, err := w.st.MarkFolderVanished(w.ctx, folders[r.IntN(len(folders))].ID); return err }},
		{"uidvalidity", func() error {
			fo := folders[r.IntN(len(folders))]
			fo.UIDValidity++
			return w.st.ResetFolder(w.ctx, fo.ID, fo.UIDValidity)
		}},
		{"reindex", onCopy(w.reindex)},
		// On its own: a sync between the two sees another version.
		{"old index", onCopy(func(k store.MessageKey) error {
			_, err := w.c.Exec(w.ctx, `UPDATE messages SET index_version = 1 WHERE store_id = $1 AND sha256 = $2`, k.Store, k.SHA256)
			return err
		})},
		{"extract", onCopy(func(k store.MessageKey) error {
			return w.extract(k, pdf(1, []string{"ok", "no_text"}[r.IntN(2)], ""), pdf(2, "no_text", ""))
		})},
		{"show text", func() error {
			_, err := w.c.Exec(w.ctx, `UPDATE message_locations SET attachment_text_ok = true WHERE id = $1`, location())
			return err
		}},
		{"ocr", onCopy(func(k store.MessageKey) error {
			p, err := w.st.AttachmentOCRPending(w.ctx, k)
			if err != nil {
				return err
			}
			if len(p.Parts) == 0 {
				return errNone
			}
			_, err = w.st.SaveAttachmentOCR(w.ctx, k, p, []store.AttachmentText{pdf(p.Parts[0], "ok", "erkannt")})
			return err
		})},
		{"extract again", onCopy(func(k store.MessageKey) error {
			_, err := w.c.Exec(w.ctx, `UPDATE attachment_index_state SET version = 1 + (version % 2) WHERE store_id = $1 AND message_sha256 = $2`, k.Store, k.SHA256)
			return err
		})},
		{"tag", func() error {
			l := location()
			if l == 0 {
				return errNone
			}
			var owner int64
			if err := w.c.QueryRow(w.ctx, `SELECT a.owner_id FROM message_locations l JOIN folders f ON f.id = l.folder_id
				JOIN accounts a ON a.id = f.account_id WHERE l.id = $1`, l).Scan(&owner); err != nil {
				return err
			}
			c := store.AnnotationChange{SHA256: w.copyOf(l).SHA256, AddTags: []string{fmt.Sprintf("t%d", r.IntN(3))}}
			if r.IntN(3) == 0 {
				c.AddTags, c.RemoveTags = nil, c.AddTags
			}
			w.change(owner, c)
			return nil
		}},
		{"sweep tags", func() error {
			n, err := w.st.SweepAnnotations(w.ctx)
			if err == nil && n == 0 {
				return errNone
			}
			return err
		}},
		{"share", func() error {
			_, err := w.st.ShareAccount(w.ctx, w.account(pick(all)).Ref(), someUser().ID)
			return err
		}},
		{"move account", func() error {
			return w.st.SetAccountOwner(w.ctx, w.account(pick(all)).Ref(), someUser().ID, true)
		}},
		{"move user", func() error { _, err := w.st.SetUserGroup(w.ctx, someUser().ID, pick(groups)); return err }},
		{"block", func() error {
			_, err := w.c.Exec(w.ctx, `UPDATE customer_groups SET no_offline_copies = NOT no_offline_copies WHERE id = $1`, pick(groups))
			return err
		}},
		{"encrypt", func() error { return w.encrypt(pick(all), r.IntN(2) == 0) }},
		{"half switch", func() error {
			_, err := w.st.SwitchContentEncryption(w.ctx, pick(all), r.IntN(2) == 0, nil)
			return err
		}},
		{"switch store", func() error { _, err := w.st.SwitchStore(w.ctx, pick(all), store.SwitchSeparate); return err }},
		{"separate", func() error {
			a := pick(all)
			if _, own := accountStore(t, w.c, a); !own {
				return errNone
			}
			return w.separate(a)
		}},
		{"split", w.split},
		{"remove", func() error {
			if r.IntN(3) > 0 {
				return errNone
			}
			_, err := w.st.DeleteOrRemoveAccount(w.ctx, w.account(pick(all)).Ref())
			return err
		}},
		{"purge", func() error {
			if r.IntN(3) > 0 {
				return errNone
			}
			return w.purge(pick(all))
		}},
		{"retention", func() error {
			if _, err := w.st.AddRetentionRule(w.ctx, store.NewRetentionRule{AccountID: pick(all), Years: 1}); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
			n, err := w.retention()
			if err == nil && n == 0 {
				return errNone
			}
			return err
		}},
	}
	// A removal deletes an account without mail, a purge any: another user
	// gets new ones.
	replaceDeleted := func(n int) {
		for _, id := range slices.Clone(all) {
			if w.str(`SELECT count(*) FROM accounts WHERE id = $1`, id) == "1" {
				continue
			}
			all = slices.DeleteFunc(all, func(a int64) bool { return a == id })
			journals = slices.DeleteFunc(journals, func(a int64) bool { return a == id })
			folders = slices.DeleteFunc(folders, func(f *store.Folder) bool { return f.AccountID == id })
			addAccounts(someUser(), 1000*(n+1)+int(id))
		}
	}
	for _, op := range ops {
		done[op.name] += 0
	}
	refused := map[string]string{}
	for step := range 300 {
		op := ops[r.IntN(len(ops))]
		if err := op.run(); err != nil {
			refused[op.name] = err.Error()
		} else {
			done[op.name]++
		}
		replaceDeleted(step)
		// Not after every step: a page then has entries of several.
		if step%3 != 0 {
			continue
		}
		for _, c := range clients {
			c.sync()
			c.check()
			if c.resyncs > 0 {
				t.Fatalf("step %d, %s: synced again", step, op.name)
			}
		}
	}
	return fmt.Sprint(refused)
}
