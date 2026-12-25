package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/attest"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The switch of an account's content encryption (#22, part 3a) with the
// job content_crypt: an own store, the legacy rows of store 0 after an
// upgrade from 1.8.0, a deduplicating group, a damaged file, writers
// racing the job, a crash and a rerun, and the switch off. The marker test
// scans every table (storetest.FindMarkers); the markers are only in
// messages the switched account holds alone, as the copies other
// accounts hold stay plaintext.

// contentMarkers are the marker words of markedRaw and contentExtras for
// message name: subject, sender name, recipient name, body, attachment
// file name, attachment text, envelope recipient.
func contentMarkers(name string) []string {
	n := strings.ToLower(name)
	return []string{"Zäpfbetreff" + n, "Ärgersender" + n, "Öhrempf" + n, "Küchentext" + n,
		"Übeldatei" + n, "Äpfelanhang" + n, "Ölumschlag" + n}
}

// markedRaw is message name with its markers in the headers and body.
func markedRaw(name string) string {
	m := contentMarkers(name)
	return fmt.Sprintf("Message-ID: <%s@example.com>\r\nFrom: %s <a@example.com>\r\nTo: %s <b@example.com>\r\n"+
		"Subject: %s Betreff\r\nDate: Fri, 5 Mar 2010 10:00:00 +0000\r\n\r\nDer %s im Text von %s\r\n",
		name, m[1], m[2], m[0], m[3], name)
}

// saveRaw archives raw as message msg into the account's INBOX.
func (e *splitEnv) saveRaw(account, msg, raw string) store.MessageKey {
	e.t.Helper()
	k, err := e.trySaveRaw(account, msg, raw)
	if err != nil {
		e.t.Fatal(err)
	}
	return k
}

// trySaveRaw is saveRaw for a job's hook, which runs outside the test's
// goroutine: it returns what fails.
func (e *splitEnv) trySaveRaw(account, msg, raw string) (store.MessageKey, error) {
	a := e.acc[account]
	stored, err := PutFor(e.ctx, e.blobs, strings.NewReader(raw), e.st.NewLookup(a.ID))
	if err != nil {
		return store.MessageKey{}, err
	}
	meta, err := BuildMeta(e.blobs, stored, false)
	if err != nil {
		return store.MessageKey{}, err
	}
	uid := e.nextUID(account)
	fo := e.folder[account]
	sent := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	if _, err := e.st.SaveBatch(e.ctx, fo.ID, uid, []store.MessageMeta{meta},
		[]store.Location{{FolderID: fo.ID, UID: uid, InternalDate: sent}}); err != nil {
		return store.MessageKey{}, err
	}
	e.shas[msg] = stored.Blob.SHA256
	return store.MessageKey{Store: stored.Blob.Store, SHA256: stored.Blob.SHA256}, nil
}

// contentExtras gives message msg of account an attachment text and an
// envelope on the account's location, with their markers, in plaintext.
func (e *splitEnv) contentExtras(account, msg string) {
	e.t.Helper()
	m := contentMarkers(msg)
	var loc, s int64
	if err := e.c.QueryRow(e.ctx, `SELECT l.id, l.store_id FROM message_locations l JOIN folders f ON f.id = l.folder_id
		WHERE f.account_id = $1 AND l.message_sha256 = $2`, e.acc[account].ID, e.shas[msg]).Scan(&loc, &s); err != nil {
		e.t.Fatal(err)
	}
	e.exec(`INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
		VALUES ($1, $2, 1, $3, 'ok', $4)`, e.shas[msg], s, m[4]+".pdf", "Der "+m[5]+" im Anhang")
	e.exec(`INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status)
		VALUES ($1, $2, 2, 'leer.pdf', 'failed')`, e.shas[msg], s)
	rcpt := []string{m[6] + "@example.com", "c@example.com"}
	e.exec(`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, helo, addr_keys)
		VALUES ($1, 'x@example.com', $2, $3, 'mx.example.com', $4)`, loc, rcpt, m[6]+"@example.com\nc@example.com", store.EnvelopeAddressKeys("x@example.com", rcpt))
}

// withContentKey makes content key 1 live and opens it in the store, as a
// start after the first switch on does, and records encryption at rest on
// (a switch on needs it).
func (e *splitEnv) withContentKey() *contentcrypt.Keys {
	e.t.Helper()
	keys := storetest.ContentKeys(e.t)
	e.exec(`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, $1)`, make([]byte, 60))
	e.exec(`INSERT INTO blob_encryption (state, generation, keyring, keyring_id, keyring_generation, current_key)
		VALUES ('on', 1, '\x00', repeat('0', 32), 1, 1)`)
	e.st.SetContentKeys(keys)
	return keys
}

// encrypt switches the account's content encryption, audited as the
// command does.
func (e *splitEnv) encrypt(account string, on bool) store.ContentSwitch {
	e.t.Helper()
	ent := store.TargetedEntry(store.ActorCLI, "account.encryption")
	sw, err := e.st.SwitchContentEncryption(store.WithAudit(e.ctx, ent), e.acc[account].ID, on, nil)
	if err != nil {
		e.t.Fatalf("switch %s %v: %v", account, on, err)
	}
	return sw
}

func (e *splitEnv) contentState(account string) string {
	e.t.Helper()
	st, err := e.st.AccountContentState(e.ctx, e.acc[account].ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return st.State
}

// dueAll makes every queued job due.
func (e *splitEnv) dueAll() {
	e.t.Helper()
	e.exec(`UPDATE jobs SET run_after = now() WHERE state = 'queued'`)
}

// runUntil runs the jobs, making the waiting ones due, until the
// account's content encryption is state or rounds runs are over.
func (e *splitEnv) runUntil(account, state string, rounds int) {
	e.t.Helper()
	for range rounds {
		e.runJobs()
		if e.contentState(account) == state {
			return
		}
		e.dueAll()
	}
	e.t.Fatalf("account %s: content encryption %s after %d rounds, want %s; job %s\n%s", account, e.contentState(account),
		rounds, state, e.jobState(store.JobContentCrypt, fmt.Sprintf("a%d", e.acc[account].ID)), e.logs.String())
}

// snapshot is every content column of the rows of a store, with their
// attachment texts and the envelopes of their locations, NULLs shown.
func (e *splitEnv) snapshot(s int64) []string {
	e.t.Helper()
	out := e.strings(`SELECT format('m %s %s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s', left(sha256, 8), crypt_version,
		quote_nullable(message_id), quote_nullable(subject), quote_nullable(from_addr), quote_nullable(to_addr),
		quote_nullable(cc_addr), quote_nullable(attachment_names), quote_nullable(in_reply_to), reference_ids,
		quote_nullable(thread_id), quote_nullable(body_text))
		FROM messages WHERE store_id = $1 ORDER BY sha256`, s)
	out = append(out, e.strings(`SELECT format('t %s %s %s|%s|%s|%s', left(message_sha256, 8), part_index, crypt_version,
		quote_nullable(filename), status, quote_nullable(body_text))
		FROM attachment_texts WHERE store_id = $1 ORDER BY message_sha256, part_index`, s)...)
	out = append(out, e.strings(`SELECT format('e %s %s|%s|%s|%s|%s', left(l.message_sha256, 8), e.crypt_version,
		quote_nullable(e.mail_from), e.rcpt_to, quote_nullable(e.rcpt_text), e.helo)
		FROM envelopes e JOIN message_locations l ON l.id = e.location_id WHERE l.store_id = $1 ORDER BY l.id`, s)...)
	return out
}

// forms counts the account store's rows, texts and envelopes per form.
func (e *splitEnv) forms(s int64) string {
	e.t.Helper()
	return fmt.Sprintf("messages %d/%d texts %d/%d envelopes %d/%d",
		e.int(`SELECT count(*) FILTER (WHERE crypt_version = 0) FROM messages WHERE store_id = $1`, s),
		e.int(`SELECT count(*) FILTER (WHERE crypt_version = 1) FROM messages WHERE store_id = $1`, s),
		e.int(`SELECT count(*) FILTER (WHERE crypt_version = 0) FROM attachment_texts WHERE store_id = $1`, s),
		e.int(`SELECT count(*) FILTER (WHERE crypt_version = 1) FROM attachment_texts WHERE store_id = $1`, s),
		e.int(`SELECT count(*) FILTER (WHERE e.crypt_version = 0) FROM envelopes e JOIN message_locations l ON l.id = e.location_id WHERE l.store_id = $1`, s),
		e.int(`SELECT count(*) FILTER (WHERE e.crypt_version = 1) FROM envelopes e JOIN message_locations l ON l.id = e.location_id WHERE l.store_id = $1`, s))
}

// leaves is what every account sees without the content columns: per
// location the hash, its row's size, created_at and attestation leaf.
func (e *splitEnv) leaves() []string {
	e.t.Helper()
	return e.strings(`
		SELECT format('%s/%s/%s %s %s %s leaf=%s', a.name, f.name, l.uid, left(l.message_sha256, 8),
		       m.size, m.created_at, coalesce(m.split_from_seq, m.seq))
		FROM message_locations l
		JOIN folders f ON f.id = l.folder_id
		JOIN accounts a ON a.id = f.account_id
		JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256
		ORDER BY 1`)
}

// attestKey makes an attestation key for the test.
func (e *splitEnv) attestKey() (string, *attest.Signer) {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "attest")
	keyFile := filepath.Join(dir, attest.DefaultKeyFile)
	if _, err := attest.Keygen(keyFile, dir); err != nil {
		e.t.Fatal(err)
	}
	key, err := attest.LoadSigner(keyFile, dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return dir, key
}

// verifyClean runs verify with the attestation check and fails on any
// finding or note.
func (e *splitEnv) verifyClean(what, dir string) {
	e.t.Helper()
	var found []string
	opts := VerifyOptions{LockTimeout: time.Second, OnFinding: func(f Finding) { found = append(found, f.Kind+" "+f.Detail) }}
	if dir != "" {
		opts.Attest = &AttestCheckOptions{Dir: dir, KeyExists: true}
	}
	res, err := Verify(e.ctx, e.st, e.blobs, opts)
	if err != nil || res.Problems() != 0 || len(found) != 0 || len(res.Notes) != 0 {
		e.t.Fatalf("%s: verify: %v %+v %v", what, found, res, err)
	}
}

func (e *splitEnv) markers(names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, contentMarkers(n)...)
	}
	return out
}

// TestContentCryptOwnStore: an account on its own store is switched on
// with messages, attachment texts and envelopes in plaintext, and another
// account's mail beside it. After the job its state is on, every row,
// text and envelope of its store is sealed under the current key with the
// same content, no table holds a marker (Done-when 2), verify is clean
// and the attestation chain verifies with the same leaves (Done-when 5),
// and both switches and the end are audited (Done-when 4). Switched off,
// every value is back exactly as it was (NULLs included), and verify is
// clean again. Counter-proof: let the conversion skip envelopes
// (convertEnvelopes with no envelopes): the run never ends, and the test
// fails in runUntil ("enabling after 3 rounds, want on").
func TestContentCryptOwnStore(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.account("bob", def)
	keys := e.withContentKey()
	for _, m := range []string{"a1", "a2", "a3"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	e.contentExtras("alice", "a1")
	e.contentExtras("alice", "a3")
	e.save("bob", "b1")
	alice := e.storeOf("alice")
	markers := e.markers("a1", "a2", "a3")
	if hits := storetest.FindMarkers(t, e.url, markers, nil); len(hits) == 0 {
		t.Fatal("the markers are not found before the switch")
	}
	plain := e.snapshot(alice)
	content := storetest.Messages(t, e.url, keys, alice)
	dir, key := e.attestKey()
	if _, err := Attest(e.ctx, e.st, dir, key); err != nil {
		t.Fatal(err)
	}
	before := e.leaves()

	sw := e.encrypt("alice", true)
	if sw.From != store.ContentOff || sw.To != store.ContentEnabling || sw.Separation != nil {
		t.Fatalf("switch: %+v", sw)
	}
	e.runUntil("alice", store.ContentOn, 3)
	if got := e.contentState("alice"); got != store.ContentOn {
		t.Fatalf("state after the job: %s", got)
	}
	if got, want := e.forms(alice), "messages 0/3 texts 0/4 envelopes 0/2"; got != want {
		t.Fatalf("forms: %s, want %s", got, want)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE crypt_version > 0 AND store_id <> $1`, alice); n != 0 {
		t.Fatalf("sealed rows outside alice's store: %d", n)
	}
	after := storetest.Messages(t, e.url, keys, alice)
	for i := range content {
		c, a := content[i].Content, after[i].Content
		a.Preview = ""
		if c.Subject != a.Subject || c.From != a.From || c.To != a.To || c.Body != a.Body || c.MessageID != a.MessageID ||
			!slices.Equal(c.AttachmentNames, a.AttachmentNames) || after[i].KeyID != 1 {
			t.Fatalf("message %d: %+v, want %+v", i, after[i], content[i])
		}
	}
	at := storetest.AttachmentTexts(t, e.url, keys, alice, e.shas["a1"])
	if len(at) != 2 || at[0].Filename != contentMarkers("a1")[4]+".pdf" || !strings.Contains(at[0].Text, contentMarkers("a1")[5]) ||
		at[1].HasText || at[1].Status != "failed" {
		t.Fatalf("attachment texts: %+v", at)
	}
	if hits := storetest.FindMarkers(t, e.url, markers, map[string]string{"log": e.logs.String()}); len(hits) != 0 {
		t.Fatalf("markers after the job: %v", hits)
	}
	if got := e.leaves(); !slices.Equal(got, before) {
		t.Fatalf("leaves changed:\nbefore %q\nafter  %q", before, got)
	}
	e.verifyClean("on", dir)
	runs, err := e.st.ContentCryptRuns(e.ctx)
	if err != nil || len(runs) != 0 {
		t.Fatalf("open runs: %+v %v", runs, err)
	}
	if got := e.strings(`SELECT format('%s %s %s rows=%s', outcome, direction, rows_done = rows_total, rows_done)
		FROM content_crypt_runs ORDER BY id`); !slices.Equal(got, []string{"done on t rows=3"}) {
		t.Fatalf("runs: %v", got)
	}

	// Off: back to exactly the plaintext.
	e.encrypt("alice", false)
	e.runUntil("alice", store.ContentOff, 3)
	if got := e.snapshot(alice); !slices.Equal(got, plain) {
		t.Fatalf("after off:\n%q\nwant\n%q", got, plain)
	}
	e.verifyClean("off", dir)
	if got := e.leaves(); !slices.Equal(got, before) {
		t.Fatalf("leaves changed by off:\nbefore %q\nafter  %q", before, got)
	}
	audit := e.strings(`SELECT format('%s %s %s>%s %s', action, target_name, details->>'from', details->>'to', coalesce(details->>'by', 'cli'))
		FROM audit_log WHERE action LIKE 'account.encryption%' ORDER BY id`)
	want := []string{
		"account.encryption alice off>enabling cli", "account.encryption_done alice enabling>on content_crypt",
		"account.encryption alice on>disabling cli", "account.encryption_done alice disabling>off content_crypt",
	}
	if !slices.Equal(audit, want) {
		t.Fatalf("audit: %q, want %q", audit, want)
	}
	// A switch the same way changes nothing and writes no entry.
	if _, err := e.st.SwitchContentEncryption(store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.encryption")),
		e.acc["alice"].ID, false, nil); !errors.Is(err, store.ErrContentUnchanged) {
		t.Fatalf("off again: %v", err)
	}
	if n := e.int(`SELECT count(*) FROM audit_log WHERE action = 'account.encryption'`); n != 2 {
		t.Fatalf("entries after a switch that changed nothing: %d", n)
	}
}

// legacyMarked is legacyThree with marked messages: alice, bob and carol
// archive m1, alice and bob m2, alice alone m3 and m4; then the upgrade
// puts every row and file into store 0.
func legacyMarked(t *testing.T) *splitEnv {
	t.Helper()
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.st.CreateGroupWith(e.ctx, "B", false)
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.account("bob", b)
	e.account("carol", def)
	for _, s := range [][2]string{{"alice", "m1"}, {"bob", "m1"}, {"carol", "m1"}, {"alice", "m2"}, {"bob", "m2"}, {"alice", "m3"}, {"alice", "m4"}} {
		if s[1] == "m3" || s[1] == "m4" {
			e.saveRaw(s[0], s[1], markedRaw(s[1]))
		} else {
			e.save(s[0], s[1])
		}
	}
	e.contentExtras("alice", "m3")
	storetest.UpgradedBlobs(t, e.url, e.blobs)
	return e
}

// TestContentCryptLegacyRows: switched on after an upgrade from 1.8.0,
// alice's rows are all in store 0. The job moves m3 and m4, which only
// she holds, into her store with their files (the old ones queued for
// removal after the grace period), waits for the split for m1 and m2,
// which others hold too, and moves them once the split gave bob and carol
// copies of their own; then it seals them. Nothing any account sees
// changes but the form, the leaves stay, the others' copies stay
// plaintext, no marker is left, and verify is clean (Done-when 1, 2 and 5
// for store 0). Counter-proof: do not count the moves on the run (no
// CountContentCryptMove in SettleRow): the test fails at "moves". A move
// of a row that other stores hold too is refused by the database even
// when SettleRow's holder check is dropped (TestStorageGuardLegacyMove
// and the existing holding triggers).
func TestContentCryptLegacyRows(t *testing.T) {
	e := legacyMarked(t)
	keys := e.withContentKey()
	alice, bob, carol := e.storeOf("alice"), e.storeOf("bob"), e.storeOf("carol")
	before := e.leaves()
	dir, key := e.attestKey()
	if _, err := Attest(e.ctx, e.st, dir, key); err != nil {
		t.Fatal(err)
	}
	m3Before := storetest.Messages(t, e.url, keys, 0)
	e.encrypt("alice", true)
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); !strings.HasPrefix(s, "queued") {
		t.Fatalf("the switch did not queue the split: %s", s)
	}
	e.runUntil("alice", store.ContentOn, 6)
	want := []string{
		fmt.Sprintf("%d %s 1", alice, e.shas["m1"][:8]), fmt.Sprintf("%d %s 1", alice, e.shas["m2"][:8]),
		fmt.Sprintf("%d %s 1", alice, e.shas["m3"][:8]), fmt.Sprintf("%d %s 1", alice, e.shas["m4"][:8]),
		fmt.Sprintf("%d %s 0", bob, e.shas["m1"][:8]), fmt.Sprintf("%d %s 0", bob, e.shas["m2"][:8]),
		fmt.Sprintf("%d %s 0", carol, e.shas["m1"][:8]),
	}
	slices.Sort(want)
	if got := e.strings(`SELECT store_id || ' ' || left(sha256, 8) || ' ' || crypt_version FROM messages ORDER BY 1`); !slices.Equal(got, want) {
		t.Fatalf("rows: %v, want %v", got, want)
	}
	if got := e.leaves(); !slices.Equal(got, before) {
		t.Fatalf("leaves changed:\nbefore %q\nafter  %q", before, got)
	}
	for _, m := range []string{"m1", "m2", "m3", "m4"} {
		if err := e.fileOK(alice, e.shas[m]); err != nil {
			t.Errorf("file of %s in alice's store: %v", m, err)
		}
		if n := e.int(`SELECT count(*) FROM blob_removals WHERE store_id = 0 AND sha256 = $1 AND due_at > now()`, e.shas[m]); n != 1 {
			t.Errorf("the store-0 file of %s is not queued for removal after the grace period: %d", m, n)
		}
	}
	if got := e.forms(alice); got != "messages 0/4 texts 0/2 envelopes 0/1" {
		t.Fatalf("forms: %s", got)
	}
	after := storetest.Messages(t, e.url, keys, alice)
	for _, b := range m3Before {
		if b.SHA256 != e.shas["m3"] {
			continue
		}
		for _, a := range after {
			if a.SHA256 == b.SHA256 && (a.Content.Subject != b.Content.Subject || a.Content.Body != b.Content.Body) {
				t.Fatalf("m3: %+v, want %+v", a.Content, b.Content)
			}
		}
	}
	if hits := storetest.FindMarkers(t, e.url, e.markers("m3", "m4"), nil); len(hits) != 0 {
		t.Fatalf("markers after the job: %v", hits)
	}
	if got := e.int(`SELECT moves FROM content_crypt_runs`); got != 4 {
		t.Fatalf("moves: %d", got)
	}
	e.verifyClean("on", dir)
	if m := e.holdingsMismatch(); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
}

// TestContentCryptDeduplicatingGroup: dave and erin share their group's
// store; dave is switched on. He gets a store of his own (the switch's
// separation, recorded on the audit entry): his message n moves there,
// the shared m is copied, and both are sealed; erin's copy of m stays in
// the group store in plaintext. No marker is left, verify is clean
// (Done-when 1, deduplicating group). Counter-proof: let the switch skip
// the separation for an account on a group store (no switchStore call):
// the test fails at "switch".
func TestContentCryptDeduplicatingGroup(t *testing.T) {
	e := newSplitEnv(t)
	g, err := e.st.CreateGroupWith(e.ctx, "D", true)
	if err != nil {
		t.Fatal(err)
	}
	e.account("dave", g)
	e.account("erin", g)
	e.withContentKey()
	e.save("dave", "m")
	e.save("erin", "m")
	e.saveRaw("dave", "n", markedRaw("n"))
	e.contentExtras("dave", "n")
	group := e.storeOf("dave")
	if group != e.storeOf("erin") {
		t.Fatal("dave and erin do not share a store")
	}
	before := e.leaves()
	sw := e.encrypt("dave", true)
	if sw.Separation == nil || sw.Separation.From != group {
		t.Fatalf("switch: %+v", sw)
	}
	own := e.storeOf("dave")
	e.runUntil("dave", store.ContentOn, 6)
	want := []string{
		fmt.Sprintf("%d %s 0", group, e.shas["m"][:8]),
		fmt.Sprintf("%d %s 1", own, e.shas["m"][:8]), fmt.Sprintf("%d %s 1", own, e.shas["n"][:8]),
	}
	slices.Sort(want)
	if got := e.strings(`SELECT store_id || ' ' || left(sha256, 8) || ' ' || crypt_version FROM messages ORDER BY 1`); !slices.Equal(got, want) {
		t.Fatalf("rows: %v, want %v", got, want)
	}
	if got := e.leaves(); !slices.Equal(got, before) {
		t.Fatalf("leaves changed:\nbefore %q\nafter  %q", before, got)
	}
	if hits := storetest.FindMarkers(t, e.url, e.markers("n"), nil); len(hits) != 0 {
		t.Fatalf("markers: %v", hits)
	}
	if got := e.strings(`SELECT format('%s %s', details->>'separation_from_store', details->>'separation_to_store')
		FROM audit_log WHERE action = 'account.encryption'`); !slices.Equal(got, []string{fmt.Sprintf("%d %d", group, own)}) {
		t.Fatalf("audit: %v", got)
	}
	e.verifyClean("on", "")
}

// TestContentCryptWaitsForDamagedFile: m3's file in store 0 is damaged.
// The job moves m4, skips m3, records that it waits for one file
// (ContentCryptRuns: "file", 1) and stays enabling; verify names the file
// (corrupt, with its path). Once the file is restored the job moves m3
// and ends on (Done-when 3). Counter-proof: drop the file reason in
// contentEnd (its case never taken): the run shows "deferred", and the
// test fails at "waiting".
func TestContentCryptWaitsForDamagedFile(t *testing.T) {
	e := legacyMarked(t)
	e.withContentKey()
	m3 := e.shas["m3"]
	f, err := e.blobs.OpenMessageIn(0, m3)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.blobs.Root(), f.Path())
	_ = f.Close()
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.encrypt("alice", true)
	for range 4 {
		e.runJobs()
		e.dueAll()
	}
	if got := e.contentState("alice"); got != store.ContentEnabling {
		t.Fatalf("state with a damaged file: %s", got)
	}
	runs, err := e.st.ContentCryptRuns(e.ctx)
	if err != nil || len(runs) != 1 || runs[0].Waiting != store.ContentWaitFile || runs[0].WaitingRows != 1 || runs[0].AccountName != "alice" {
		t.Fatalf("waiting: %+v %v", runs, err)
	}
	var found []string
	if _, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second, OnFinding: func(f Finding) {
		found = append(found, f.Kind+" "+f.Path)
	}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(found, "corrupt "+filepath.ToSlash(f.Path())) {
		t.Fatalf("verify does not name the file %s: %v", f.Path(), found)
	}
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	e.dueAll()
	e.runUntil("alice", store.ContentOn, 6)
	if n := e.int(`SELECT count(*) FROM messages WHERE store_id = 0 AND sha256 = $1`, m3); n != 0 {
		t.Fatalf("m3 still in store 0")
	}
}

// TestContentCryptCrashAndRerun: the job stops after its first batch of
// one row (a crash between two batches); the rerun goes on from what is
// left, converts every row once, and ends on; a second run of the job and
// a conversion over the finished store change nothing (Done-when 1, after
// a crash and rerun). Counter-proof: let ContentWrongRows return every
// row whatever its form: the conversion of the finished account takes
// rows again, and the test fails at "a conversion of a finished
// account".
func TestContentCryptCrashAndRerun(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.withContentKey()
	for _, m := range []string{"c1", "c2", "c3", "c4"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	alice := e.storeOf("alice")
	e.sp.batch = 1
	crashed := false
	e.sp.beforeConvert = func(_ int64, after string) error {
		if after != "" && !crashed {
			crashed = true
			return errors.New("crash")
		}
		return nil
	}
	e.encrypt("alice", true)
	e.runJobs()
	if !crashed {
		t.Fatal("no crash")
	}
	if got := e.forms(alice); got != "messages 3/1 texts 0/0 envelopes 0/0" {
		t.Fatalf("forms after the crash: %s", got)
	}
	e.runUntil("alice", store.ContentOn, 4)
	if got := e.int(`SELECT rows_done FROM content_crypt_runs`); got != 4 {
		t.Fatalf("rows_done: %d", got)
	}
	snap := e.snapshot(alice)
	sealed := e.strings(`SELECT encode(sealed_meta, 'hex') FROM messages WHERE store_id = $1 ORDER BY sha256`, alice)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.ContentCryptJob(e.acc["alice"].ID)}, true); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	b, err := e.st.ConvertContent(e.ctx, e.acc["alice"].ID, alice, store.ContentEnabling, "", 0, 0)
	if err != nil || b.Converted != 0 || !b.End {
		t.Fatalf("a conversion of a finished account: %+v %v", b, err)
	}
	if got := e.snapshot(alice); !slices.Equal(got, snap) {
		t.Fatalf("a rerun changed rows: %q", got)
	}
	if got := e.strings(`SELECT encode(sealed_meta, 'hex') FROM messages WHERE store_id = $1 ORDER BY sha256`, alice); !slices.Equal(got, sealed) {
		t.Fatal("a rerun sealed rows again")
	}
}

// TestContentCryptSaveDuringJob (#22, part 3a plan test, added by #110):
// a message saved while the job converts an account it switches on lands
// sealed, and the job does not convert it again: its sealed form is the
// one of its save, and the run counts only the rows it converted. The
// save runs in the job's hook before its second batch, so the job's
// workers and the test's goroutine never touch e's maps at once.
// Counter-proof: let writers seal only for an account that is on (drop
// ContentEnabling from the check in store/content_write.go): the message
// is saved in plaintext, at "the save during the job".
func TestContentCryptSaveDuringJob(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.withContentKey()
	for _, m := range []string{"j1", "j2", "j3"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	alice := e.storeOf("alice")
	e.sp.batch = 1
	var saveErr error
	saved := false
	var form int64
	var atSave string
	e.sp.beforeConvert = func(_ int64, after string) error {
		if after == "" || saved {
			return nil
		}
		saved = true
		if _, saveErr = e.trySaveRaw("alice", "j9", markedRaw("j9")); saveErr != nil {
			return saveErr
		}
		// The test's goroutine waits in runJobs: e.c is free.
		saveErr = e.c.QueryRow(e.ctx, `SELECT crypt_version, coalesce(encode(sealed_meta, 'hex'), '') FROM messages WHERE store_id = $1 AND sha256 = $2`,
			alice, e.shas["j9"]).Scan(&form, &atSave)
		return saveErr
	}
	e.encrypt("alice", true)
	e.runJobs()
	if !saved || saveErr != nil {
		t.Fatalf("no save during the job: %v %v", saved, saveErr)
	}
	if form != 1 {
		t.Fatalf("the save during the job: version %d", form)
	}
	e.runUntil("alice", store.ContentOn, 4)
	if got := e.strings(`SELECT encode(sealed_meta, 'hex') FROM messages WHERE store_id = $1 AND sha256 = $2`, alice, e.shas["j9"]); !slices.Equal(got, []string{atSave}) {
		t.Fatal("the job sealed the saved message again")
	}
	if got := e.int(`SELECT rows_done FROM content_crypt_runs`); got != 3 {
		t.Fatalf("rows_done: %d, want 3", got)
	}
	if got := e.forms(alice); got != "messages 0/4 texts 0/0 envelopes 0/0" {
		t.Fatalf("forms: %s", got)
	}
}

// TestContentCryptRaces: writers of attachment texts and reindexes run
// against the job. A transaction that holds a row FOR SHARE, as
// SaveAttachmentTexts does once it read the row's form, and writes a
// plaintext text, makes the conversion wait (it locks the row before it
// reads the texts) and then seal that text with the row. Writers that
// start while or after the job converts write the sealed form; at the end
// every value is sealed and no marker is left (Done-when 1, with
// attachment texts and reindexes racing). Counter-proof: read the
// batch's attachment texts before locking its rows (ConvertTexts before
// LockConvertLocations in converter.run): the conversion seals the row
// without the new text, its commit fails on the form check (SQLSTATE
// 23514), and the test fails at "state". Then a transaction that holds a
// row FOR NO KEY UPDATE, as SetIndexData does, and writes a new plaintext
// body and recipients, makes the conversion wait for the row and then
// seal the new content (review 1 finding 2). Counter-proof: read the
// batch's rows without FOR UPDATE in LockConvertRows: the attachment text
// part fails first (SQLSTATE 23514); with that part left out, the job
// seals the old content of r2, and the test fails at "r2 after the
// reindex".
func TestContentCryptRaces(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	keys := e.withContentKey()
	names := []string{"r1", "r2", "r3", "r4", "r5", "r6"}
	for _, m := range names {
		e.saveRaw("alice", m, markedRaw(m))
	}
	alice := e.storeOf("alice")
	r1 := e.shas["r1"]

	// A writer that holds r1 and writes a plaintext text, on a
	// connection of its own.
	e.encrypt("alice", true)
	wc, err := pgx.Connect(e.ctx, e.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wc.Close(context.Background()) }()
	tx, err := wc.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR KEY SHARE`, e.acc["alice"].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM messages WHERE store_id = $1 AND sha256 = $2 FOR SHARE`, alice, r1); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go e.runJobsErr(done)
	e.waitLocks(1, done)
	m := contentMarkers("r1")
	if _, err := tx.Exec(e.ctx, `INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
		VALUES ($1, $2, 1, $3, 'ok', $4)`, r1, alice, m[4]+".pdf", m[5]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the job after the writer: %v", err)
	}
	if got := e.contentState("alice"); got != store.ContentOn {
		t.Fatalf("state: %s, job %s\n%s", got, e.jobState(store.JobContentCrypt, fmt.Sprintf("a%d", e.acc["alice"].ID)), e.logs.String())
	}

	// A reindex that holds r2 FOR NO KEY UPDATE, as SetIndexData does
	// once it read the row's form (plaintext), and writes its new body and
	// recipients in plaintext: the conversion waits for the row and then
	// seals the new content.
	e.encrypt("alice", false)
	e.runUntil("alice", store.ContentOff, 3)
	e.encrypt("alice", true)
	r2 := e.shas["r2"]
	rx, err := wc.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rx.Rollback(context.Background()) }()
	if _, err := rx.Exec(e.ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR KEY SHARE`, e.acc["alice"].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rx.Exec(e.ctx, `SELECT 1 FROM messages WHERE store_id = $1 AND sha256 = $2 FOR NO KEY UPDATE`, alice, r2); err != nil {
		t.Fatal(err)
	}
	done = make(chan error, 1)
	go e.runJobsErr(done)
	e.waitLocks(1, done)
	m2 := contentMarkers("r2")
	newBody, newTo := "Der "+m2[3]+" neu indiziert", m2[2]+" Neu <neu@example.com>"
	if _, err := rx.Exec(e.ctx, `UPDATE messages SET body_text = $3, to_addr = $4 WHERE store_id = $1 AND sha256 = $2 AND crypt_version = 0`,
		alice, r2, newBody, newTo); err != nil {
		t.Fatal(err)
	}
	if err := rx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the job after the reindex: %v", err)
	}
	e.runUntil("alice", store.ContentOn, 3)
	for _, r := range storetest.Messages(t, e.url, keys, alice) {
		if r.SHA256 != r2 {
			continue
		}
		if r.CryptVersion != 1 || r.Content.Body != newBody || r.Content.To != newTo {
			t.Fatalf("r2 after the reindex: version %d, body %q, to %q; want sealed with %q, %q", r.CryptVersion, r.Content.Body, r.Content.To, newBody, newTo)
		}
	}
	if hits := storetest.FindMarkers(t, e.url, e.markers(names...), nil); len(hits) != 0 {
		t.Fatalf("markers after the reindex: %v", hits)
	}

	// Writers racing a second walk: switched off and on again, the job
	// runs while texts are saved and rows reindexed.
	e.encrypt("alice", false)
	e.runUntil("alice", store.ContentOff, 3)
	e.encrypt("alice", true)
	e.sp.batch = 1
	var wg sync.WaitGroup
	errs := make(chan error, 2*len(names)+1)
	ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(t))
	defer cancel()
	wg.Go(func() {
		for _, n := range names {
			k := store.MessageKey{Store: alice, SHA256: e.shas[n]}
			mk := contentMarkers(n)
			if _, err := e.st.SaveAttachmentTexts(ctx, k, []store.AttachmentText{{Part: 3, Filename: mk[4] + "-2.pdf", Status: "ok", Text: mk[5] + " zwei"}}, nil, 0); err != nil {
				errs <- fmt.Errorf("texts of %s: %w", n, err)
			}
			if _, err := e.st.SetIndexData(ctx, []store.Indexed{{SHA256: e.shas[n], Store: alice, IndexData: store.IndexData{
				BodyText: "Der " + mk[3] + " neu", To: mk[2] + " <b@example.com>", ReferenceIDs: []string{n + "-ref@example.com"},
			}}}); err != nil {
				errs <- fmt.Errorf("reindex of %s: %w", n, err)
			}
		}
	})
	wg.Go(func() {
		e.runJobsCtx(ctx, errs)
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	e.runUntil("alice", store.ContentOn, 4)
	if got := e.forms(alice); !strings.HasPrefix(got, "messages 0/6 texts 0/") || !strings.HasSuffix(got, "envelopes 0/0") {
		t.Fatalf("forms: %s", got)
	}
	if hits := storetest.FindMarkers(t, e.url, e.markers(names...), nil); len(hits) != 0 {
		t.Fatalf("markers: %v", hits)
	}
	for _, r := range storetest.Messages(t, e.url, keys, alice) {
		if r.CryptVersion != 1 {
			t.Fatalf("row %s: version %d", r.SHA256, r.CryptVersion)
		}
	}
	e.verifyClean("after the races", "")
}

// runJobsErr runs the queue like runJobs and sends its error.
func (e *splitEnv) runJobsErr(done chan<- error) {
	ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(e.t))
	defer cancel()
	e.runJobsCtx(ctx, done)
}

// runJobsCtx runs the queue until nothing is due and sends its error (nil
// too) to errs; a job that failed with an error of its own (code
// "internal") is an error too.
func (e *splitEnv) runJobsCtx(ctx context.Context, errs chan<- error) {
	reg := &jobs.Registry{}
	if err := e.sp.Register(reg); err != nil {
		errs <- err
		return
	}
	if err := (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx); err != nil {
		errs <- err
		return
	}
	c, err := pgx.Connect(ctx, e.url)
	if err != nil {
		errs <- err
		return
	}
	defer func() { _ = c.Close(context.Background()) }()
	var n int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE last_error = 'internal'`).Scan(&n); err != nil {
		errs <- err
		return
	}
	if n > 0 {
		errs <- fmt.Errorf("%d jobs failed:\n%s", n, e.logs.String())
		return
	}
	errs <- nil
}

// TestVerifyContentFindings: verify names a plaintext row in a store whose
// account's content encryption is on (plaintext-content), a sealed value
// that does not open (sealed-unreadable) and one under a content key that
// is not live (content-key), each with its table and message; the other
// rows give no finding. Counter-proof: drop the live-key case in
// contentChecker.check: the row under the retired key is not reported as
// content-key, and the test fails at "findings".
func TestVerifyContentFindings(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.account("bob", def)
	e.withContentKey()
	for _, m := range []string{"v1", "v2", "v3"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	e.saveRaw("bob", "w1", markedRaw("w1"))
	e.encrypt("alice", true)
	e.runUntil("alice", store.ContentOn, 3)
	storetest.SetContentState(e.t, e.url, e.acc["bob"].ID, store.ContentOn)
	e.exec(`INSERT INTO content_keys (id, retired_at) VALUES (2, now())`)
	e.exec(`SET session_replication_role = replica`)
	e.exec(`UPDATE messages SET sealed_meta = set_byte(sealed_meta, 20, get_byte(sealed_meta, 20) # 1) WHERE sha256 = $1`, e.shas["v2"])
	e.exec(`UPDATE messages SET crypt_key_id = 2 WHERE sha256 = $1`, e.shas["v3"])
	e.exec(`SET session_replication_role = DEFAULT`)
	var found []string
	if _, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second, OnFinding: func(f Finding) {
		for _, m := range []string{"v1", "v2", "v3", "w1"} {
			if strings.Contains(f.Detail, e.shas[m]) && strings.HasPrefix(f.Detail, "messages of message") {
				found = append(found, f.Kind+" "+m)
			}
		}
	}}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	want := []string{FindingContentKey + " v3", FindingPlaintextContent + " w1", FindingSealedUnreadable + " v2"}
	if !slices.Equal(found, want) {
		t.Fatalf("findings: %q, want %q", found, want)
	}
}

// TestContentCryptReseal (#22, part 3a, "reseals rows not on the current
// key"; review 2 finding 3): an account on under content key 1; key 2
// becomes current; switched off and on again before the job runs (on
// again during disabling), the job ends on, with every row, attachment
// text and envelope of the account's store sealed under key 2 and the
// same content, no marker in any table, and verify clean. Switched off,
// every value is back exactly as it was. Counter-proof: compare only the
// form, not the key, in converter.wrong and in the queries of rows in the
// wrong form (ContentWrongRows, CountContentWrongRows, ContentWrong*):
// the rows stay under key 1 and the test fails at "under key 2".
func TestContentCryptReseal(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	keys := e.withContentKey()
	for _, m := range []string{"a1", "a2", "a3"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	e.contentExtras("alice", "a1")
	alice := e.storeOf("alice")
	plain := e.snapshot(alice)
	e.encrypt("alice", true)
	e.runUntil("alice", store.ContentOn, 3)
	before := storetest.Messages(t, e.url, keys, alice)
	texts := func() []storetest.AttachmentRow {
		return storetest.AttachmentTexts(t, e.url, keys, alice, e.shas["a1"])
	}
	textsBefore := texts()
	var loc int64
	if err := e.c.QueryRow(e.ctx, `SELECT e.location_id FROM envelopes e JOIN message_locations l ON l.id = e.location_id
		WHERE l.store_id = $1`, alice).Scan(&loc); err != nil {
		t.Fatal(err)
	}
	envBefore, _ := storetest.Envelope(t, e.url, keys, loc)
	keyIDs := func() []string {
		return e.strings(`SELECT 'message ' || crypt_version || '/' || coalesce(crypt_key_id, 0) FROM messages WHERE store_id = $1
			UNION ALL SELECT 'text ' || crypt_version || '/' || coalesce(crypt_key_id, 0) FROM attachment_texts WHERE store_id = $1
			UNION ALL SELECT 'envelope ' || e.crypt_version || '/' || coalesce(e.crypt_key_id, 0) FROM envelopes e
			JOIN message_locations l ON l.id = e.location_id WHERE l.store_id = $1 ORDER BY 1`, alice)
	}
	want1 := []string{"envelope 1/1", "message 1/1", "message 1/1", "message 1/1", "text 1/1", "text 1/1"}
	if got := keyIDs(); !slices.Equal(got, want1) {
		t.Fatalf("under key 1: %q, want %q", got, want1)
	}

	// Key 2 becomes current, as after a start that created it.
	k2 := make([]byte, contentcrypt.KeySize)
	if _, err := rand.Read(k2); err != nil {
		t.Fatal(err)
	}
	if err := keys.Add(2, k2); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (2, 1, $1)`, make([]byte, 60))
	if keys.Current() != 2 {
		t.Fatalf("current key %d, want 2", keys.Current())
	}
	e.encrypt("alice", false)
	if sw := e.encrypt("alice", true); sw.From != store.ContentDisabling || sw.To != store.ContentEnabling {
		t.Fatalf("on again: %+v", sw)
	}
	e.runUntil("alice", store.ContentOn, 4)
	want2 := []string{"envelope 1/2", "message 1/2", "message 1/2", "message 1/2", "text 1/2", "text 1/2"}
	if got := keyIDs(); !slices.Equal(got, want2) {
		t.Fatalf("under key 2: %q, want %q", got, want2)
	}
	after := storetest.Messages(t, e.url, keys, alice)
	for i := range before {
		if !reflect.DeepEqual(before[i].Content, after[i].Content) || after[i].KeyID != 2 {
			t.Fatalf("message %d after the reseal: %+v, want the content of %+v under key 2", i, after[i], before[i])
		}
	}
	textsAfter := texts()
	for i := range textsBefore {
		if textsBefore[i].Filename != textsAfter[i].Filename || textsBefore[i].Text != textsAfter[i].Text || textsBefore[i].Status != textsAfter[i].Status {
			t.Fatalf("attachment text %d after the reseal: %+v, want %+v", i, textsAfter[i], textsBefore[i])
		}
	}
	if envAfter, ok := storetest.Envelope(t, e.url, keys, loc); !ok || envAfter.MailFrom != envBefore.MailFrom ||
		!slices.Equal(envAfter.RcptTo, envBefore.RcptTo) || envAfter.HELO != envBefore.HELO {
		t.Fatalf("envelope after the reseal: %+v, want %+v", envAfter, envBefore)
	}
	if hits := storetest.FindMarkers(t, e.url, e.markers("a1", "a2", "a3"), nil); len(hits) != 0 {
		t.Fatalf("markers after the reseal: %v", hits)
	}
	e.verifyClean("resealed", "")

	e.encrypt("alice", false)
	e.runUntil("alice", store.ContentOff, 3)
	if got := e.snapshot(alice); !slices.Equal(got, plain) {
		t.Fatalf("after off:\n%q\nwant\n%q", got, plain)
	}
}

// TestContentCryptOffWhileWaiting (review 2 finding 5): the run waits for
// a damaged file, its job queued for a later attempt; the switch off
// makes the job due at once with a fresh cursor, and the job decrypts the
// account without being made due by the test, with the off run's total
// set. Counter-proof: drop RestartQueuedJob from SwitchContentEncryption:
// the job stays queued for later, and the test fails at "the job after
// off".
func TestContentCryptOffWhileWaiting(t *testing.T) {
	e := legacyMarked(t)
	e.withContentKey()
	f, err := e.blobs.OpenMessageIn(0, e.shas["m3"])
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.blobs.Root(), f.Path())
	_ = f.Close()
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.encrypt("alice", true)
	for range 4 {
		e.runJobs()
		e.dueAll()
	}
	e.runJobs()
	key := fmt.Sprintf("a%d", e.acc["alice"].ID)
	job := func() string {
		t.Helper()
		return e.strings(`SELECT format('%s due=%s payload=%s', state, run_after <= now(), payload) FROM jobs WHERE kind = $1 AND key = $2`,
			store.JobContentCrypt, key)[0]
	}
	if got := job(); !strings.HasPrefix(got, "queued due=f") || !strings.Contains(got, `"wait": true`) {
		t.Fatalf("the job while it waits: %s", got)
	}
	e.encrypt("alice", false)
	if got := job(); got != "queued due=t payload={}" {
		t.Fatalf("the job after off: %s", got)
	}
	e.runJobs()
	if got := e.contentState("alice"); got != store.ContentOff {
		t.Fatalf("state after one run of the jobs: %s, job %s", got, job())
	}
	if got := e.strings(`SELECT format('%s %s of %s', direction, rows_done, rows_total) FROM content_crypt_runs
		WHERE account_id = $1 AND outcome = 'done'`, e.acc["alice"].ID); len(got) != 1 || got[0] == "off 0 of 0" || !strings.HasPrefix(got[0], "off ") {
		t.Fatalf("the off run: %q", got)
	}
}

// TestContentCryptSwitchDuringWaitingStep (#116): the switch off meets
// the job while its step reports a wait (the row is running, so the
// switch only asks for a rerun); the retry honours the rerun, and the job
// decrypts the account in the same run of the pool, without being made
// due by the test, with the off run's total set. Counter-proof: the old
// RetryJob (the rerun dropped, queued after the backoff): the test fails
// at "state after the switch during a waiting step: disabling".
func TestContentCryptSwitchDuringWaitingStep(t *testing.T) {
	e := legacyMarked(t)
	e.withContentKey()
	f, err := e.blobs.OpenMessageIn(0, e.shas["m3"])
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.blobs.Root(), f.Path())
	_ = f.Close()
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.encrypt("alice", true)
	for range 4 {
		e.runJobs()
		e.dueAll()
	}
	e.runJobs()
	key := fmt.Sprintf("a%d", e.acc["alice"].ID)
	if got := e.strings(`SELECT format('%s due=%s payload=%s', state, run_after <= now(), payload) FROM jobs WHERE kind = $1 AND key = $2`,
		store.JobContentCrypt, key)[0]; !strings.HasPrefix(got, "queued due=f") || !strings.Contains(got, `"wait": true`) {
		t.Fatalf("the job while it waits: %s", got)
	}
	e.dueAll()
	// One run of the pool, whose content_crypt handler switches alice off
	// when its step first reports the wait, before it returns that error.
	var once sync.Once
	var switchErr error
	reg := &jobs.Registry{}
	for _, k := range e.sp.Kinds() {
		if k.Name == store.JobContentCrypt {
			inner := k.Handler
			k.Handler = func(ctx context.Context, j jobs.Job) error {
				err := inner(ctx, j)
				if jobs.ErrorCode(err) == CodeContentWaiting {
					once.Do(func() {
						ent := store.TargetedEntry(store.ActorCLI, "account.encryption")
						_, switchErr = e.st.SwitchContentEncryption(store.WithAudit(ctx, ent), e.acc["alice"].ID, false, nil)
					})
				}
				return err
			}
		}
		if err := reg.Register(k); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(t))
	defer cancel()
	if err := (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if switchErr != nil {
		t.Fatalf("switch off during the waiting step: %v", switchErr)
	}
	if got := e.contentState("alice"); got != store.ContentOff {
		t.Fatalf("state after the switch during a waiting step: %s", got)
	}
	if got := e.strings(`SELECT format('%s %s of %s', direction, rows_done, rows_total) FROM content_crypt_runs
		WHERE account_id = $1 AND outcome = 'done'`, e.acc["alice"].ID); len(got) != 1 || got[0] == "off 0 of 0" || !strings.HasPrefix(got[0], "off ") {
		t.Fatalf("the off run: %q", got)
	}
}

// TestContentCryptDropsOldCursor (review 1 finding 6): a job step that
// was running during a switch saves the cursor of the old run; the next
// step, of the new run, drops it and walks from the beginning, setting
// the new run's total before its first batch. Counter-proof: drop the
// comparison of the cursor's run in contentCrypt: the first batch of the
// off run sees a total of 0, and the test fails at "total at the first
// batch".
func TestContentCryptDropsOldCursor(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.withContentKey()
	for _, m := range []string{"d1", "d2", "d3"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	e.encrypt("alice", true)
	e.runUntil("alice", store.ContentOn, 3)
	onRun := e.int(`SELECT max(id) FROM content_crypt_runs WHERE account_id = $1`, e.acc["alice"].ID)
	e.encrypt("alice", false)
	// The cursor the running step of the old run saved after the switch.
	e.exec(`UPDATE jobs SET payload = $3 WHERE kind = $1 AND key = $2`, store.JobContentCrypt, fmt.Sprintf("a%d", e.acc["alice"].ID),
		fmt.Sprintf(`{"run": %d, "convert": true, "counted": true, "after": %q}`, onRun, e.shas["d1"]))
	first := int64(-1)
	e.sp.beforeConvert = func(account int64, _ string) error {
		if first >= 0 {
			return nil
		}
		runs, err := e.st.ContentCryptRuns(e.ctx)
		if err != nil {
			return err
		}
		for _, r := range runs {
			if r.Account == account {
				first = r.Total
			}
		}
		return nil
	}
	e.runUntil("alice", store.ContentOff, 3)
	if first != 3 {
		t.Fatalf("total at the first batch of the off run: %d, want 3", first)
	}
}

// TestContentCryptResealAfterRekey (#22, part 3b): an account on under
// content key 1; the rekey creates key 2 and queues a reseal run, keeping
// key 1 while rows name it. The job, due at once, seals every value under
// key 2 with the same content, ends the run (direction reseal, done) with
// the account on, and retires key 1, which no row names any more; verify
// is clean; the reseal run counted the two rows. Counter-proof: let the
// job never see a reseal (reseal := false in place of reseal :=
// st.State == store.ContentOn && dir == store.ContentRunReseal): the rows
// stay under key 1 and the test fails at "under key 2".
func TestContentCryptResealAfterRekey(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	keys := e.withContentKey()
	for _, m := range []string{"a1", "a2"} {
		e.saveRaw("alice", m, markedRaw(m))
	}
	e.contentExtras("alice", "a1")
	alice := e.storeOf("alice")
	e.encrypt("alice", true)
	e.runUntil("alice", store.ContentOn, 3)
	before := storetest.Messages(t, e.url, keys, alice)

	k2 := make([]byte, contentcrypt.KeySize)
	if _, err := rand.Read(k2); err != nil {
		t.Fatal(err)
	}
	wrap := func(uint16) (store.WrappedContentKey, error) {
		return store.WrappedContentKey{DataKeyID: 2, Wrapped: make([]byte, 60), Key: bytes.Clone(k2)}, nil
	}
	rewrap := func(store.ContentKey) (store.WrappedContentKey, bool, error) {
		return store.WrappedContentKey{DataKeyID: 2, Wrapped: make([]byte, 60), Key: make([]byte, contentcrypt.KeySize)}, true, nil // no tags and notes here to open with it
	}
	r, err := e.st.RekeyContentKeys(e.ctx, 2, wrap, rewrap)
	if err != nil || r.Created != 2 || r.Retired != 0 || len(r.Resealed) != 1 {
		t.Fatalf("rekey: %+v %v", r, err)
	}
	// The next start opens key 2 as the current one.
	if err := keys.Add(2, k2); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	if got := e.contentState("alice"); got != store.ContentOn {
		t.Fatalf("state: %s", got)
	}
	if got := e.strings(`SELECT DISTINCT 'k' || crypt_key_id FROM messages WHERE store_id = $1
		UNION SELECT DISTINCT 'k' || crypt_key_id FROM attachment_texts WHERE store_id = $1 AND crypt_version = 1
		UNION SELECT DISTINCT 'k' || e.crypt_key_id FROM envelopes e JOIN message_locations l ON l.id = e.location_id WHERE l.store_id = $1`, alice); !slices.Equal(got, []string{"k2"}) {
		t.Fatalf("under key 2: %q", got)
	}
	after := storetest.Messages(t, e.url, keys, alice)
	for i := range before {
		if !reflect.DeepEqual(before[i].Content, after[i].Content) {
			t.Fatalf("message %d after the reseal: %+v, want %+v", i, after[i], before[i])
		}
	}
	if got := e.strings(`SELECT direction || ' ' || coalesce(outcome, 'open') || ' ' || rows_total FROM content_crypt_runs WHERE direction = 'reseal'`); !slices.Equal(got, []string{"reseal done 2"}) {
		t.Fatalf("reseal run: %q", got)
	}
	if got := e.strings(`SELECT direction || ' ' || coalesce(outcome, 'open') FROM content_crypt_runs ORDER BY id`); !slices.Equal(got, []string{"on done", "reseal done"}) {
		t.Fatalf("runs: %q", got)
	}
	if got := e.strings(`SELECT id || ' ' || (retired_at IS NOT NULL) FROM content_keys ORDER BY id`); !slices.Equal(got, []string{"1 true", "2 false"}) {
		t.Fatalf("content keys: %q", got)
	}
	e.verifyClean("resealed after the rekey", "")
}
