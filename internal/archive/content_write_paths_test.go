package archive_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/jreport/jreporttest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// Content encryption, part 1b (#22, pklnx/archivum#70): every write path
// seals, tokenizes and tags into an encrypted account's store. The same
// mail goes through every path twice: into encrypted accounts in one
// database and into plaintext accounts in another. The sealed values of
// the first must open to exactly what the second holds in its plaintext
// columns, and no seeded marker may be found anywhere in the first
// database (the marker test), nor in the logs.

// Marker words: each carries a non-ASCII letter in its first three
// characters (storetest.FindMarkers), one per content field; the path's
// tag follows, so every path seeds its own words.
const (
	mkSubject   = "zäqsubject"
	mkFrom      = "zöqsender"
	mkTo        = "züqrecipient"
	mkCc        = "zåqcopy"
	mkFile      = "zæqfile"
	mkMsgID     = "zøqmsgid"
	mkReply     = "zéqreply"
	mkRef       = "zèqref"
	mkBody      = "zêqbody"
	mkPart      = "zôqpart"
	mkText      = "zîqtext"
	mkEnvFrom   = "zûqenvfrom"
	mkEnvRcpt   = "zýqenvrcpt"
	mkHELO      = "zçqhelo"
	contentDate = "Tue, 3 Mar 2026 10:00:00 +0000"
)

// longRun is a text without a blank that PostgreSQL's parser is slow on
// (mime.IndexText); 2 kB of it cost little even unprepared.
var longRun = strings.Repeat("a@1", 700)

// markerRaw is a message whose every content field holds the marker of
// tag, with a PDF attachment.
func markerRaw(tag, date string) []byte {
	return []byte("Message-ID: <" + mkMsgID + tag + "@example.com>\r\n" +
		"In-Reply-To: <" + mkReply + tag + "@example.com>\r\n" +
		"References: <" + mkRef + tag + "@example.com> <" + mkReply + tag + "@example.com>\r\n" +
		"From: " + mkFrom + tag + " <from@example.com>\r\n" +
		"To: " + mkTo + tag + " <to@example.com>\r\n" +
		"Cc: " + mkCc + tag + " <cc@example.com>\r\n" +
		"Subject: " + mkSubject + tag + "\r\n" +
		"Date: " + date + "\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" + mkBody + tag + " Grüße aus Köln. " + longRun + " <!-- Ende\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"" + mkFile + tag + ".pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n--b--\r\n")
}

// contentMarkers are the marker words of the tags.
func contentMarkers(tags ...string) []string {
	var out []string
	for _, tag := range tags {
		for _, m := range []string{mkSubject, mkFrom, mkTo, mkCc, mkFile, mkMsgID, mkReply, mkRef, mkBody, mkPart, mkText, mkEnvFrom, mkEnvRcpt, mkHELO} {
			out = append(out, m+tag)
		}
	}
	return out
}

// The write paths and the accounts they write into.
var contentPaths = []string{"sync", "mbox", "maildir", "eml", "journal", "exchange", "fill", "smtp", "smtptwo"}

// contentEnv is one run of every write path, into encrypted accounts or
// into plaintext ones.
type contentEnv struct {
	*fixture
	encrypted bool
	keys      *contentcrypt.Keys
	acc       map[string]*store.Account
	errs      []string
}

func newContentEnv(t *testing.T, encrypted bool) *contentEnv {
	t.Helper()
	syncUser := imapmemserver.NewUser("zsync", "pw-s")
	imaptest.CreateMailboxes(t, syncUser, "INBOX")
	imaptest.Append(t, syncUser, "INBOX", markerRaw("sync", contentDate))
	fillUser := imapmemserver.NewUser("zfill", "pw-f")
	imaptest.CreateMailboxes(t, fillUser, "INBOX")
	imaptest.AppendAt(t, fillUser, "INBOX", markerRaw("fill", contentDate), fillCutoff.Add(-48*time.Hour))
	imaptest.AppendAt(t, fillUser, "INBOX", markerRaw("recur", contentDate), fillCutoff.Add(2*time.Hour))
	e := &contentEnv{fixture: newFixture(t, syncUser, fillUser), encrypted: encrypted, acc: map[string]*store.Account{}}
	e.keys = storetest.ContentKeys(t)
	e.store.SetContentKeys(e.keys)
	// Accounts without an owner have their own store (#35).
	e.addAccount("sync", "zsync", "pw-s")
	for _, name := range []string{"mbox", "maildir", "eml"} {
		a := &store.Account{Kind: store.KindImport, Name: name}
		if err := e.store.CreateAccount(e.ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"journal", "exchange", "fill", "smtp", "smtptwo"} {
		a := &store.Account{Name: name, Enabled: true}
		if err := e.store.CreateSMTPAccount(e.ctx, a, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
	}
	accs, err := e.store.ListAccounts(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accs {
		e.acc[a.Name] = a
		if encrypted {
			storetest.SetContentState(t, e.dbURL, a.ID, store.ContentOn)
		}
	}
	return e
}

func (e *contentEnv) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func (e *contentEnv) importer() *archive.Importer {
	return &archive.Importer{Store: e.store, Blobs: e.blobs, Logger: e.logger(), BatchSize: 2, Now: func() time.Time { return importStart }}
}

// check records an error of a write path (for the marker scan) and fails.
func (e *contentEnv) check(what string, err error) {
	e.t.Helper()
	if err != nil {
		e.errs = append(e.errs, err.Error())
		e.t.Fatalf("%s: %v", what, err)
	}
}

// runAll writes the mail of every path.
func (e *contentEnv) runAll() {
	t := e.t
	t.Helper()
	// IMAP sync.
	res := e.sync()["sync"]
	if res.Err != nil {
		e.errs = append(e.errs, res.Err.Error())
	}
	expectResult(t, res, 1, 1)
	// Import: mbox, Maildir and EML.
	dir := t.TempDir()
	mbox := filepath.Join(dir, "in.mbox")
	writeFile(t, mbox, append([]byte("From MAILER-DAEMON Tue Mar  3 10:00:00 2026\n"), append(lf(markerRaw("mbox", contentDate)), '\n')...))
	md := filepath.Join(dir, "Maildir")
	for _, sub := range []string{"cur", "new", "tmp"} {
		if err := os.MkdirAll(filepath.Join(md, sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(md, "cur", "1.host:2,S"), markerRaw("maildir", contentDate))
	eml := filepath.Join(dir, "eml")
	writeFile(t, filepath.Join(eml, "a.eml"), markerRaw("eml", contentDate))
	for _, src := range []struct{ name, format, path string }{{"mbox", "mbox", mbox}, {"maildir", "maildir", md}, {"eml", "eml", eml}} {
		folders, _, err := archive.ImportFolders(src.format, src.path, "Saved")
		e.check("import "+src.name, err)
		r, err := e.importer().Import(e.ctx, e.acc[src.name], folders)
		e.check("import "+src.name, err)
		if r.Status != "ok" || r.Total().Added != 1 {
			t.Fatalf("import %s: %s %+v", src.name, r.Status, r.Total())
		}
	}
	// Journal import.
	jdir := filepath.Join(dir, "journal")
	writeFile(t, filepath.Join(jdir, "1.eml"), markerRaw("journal", contentDate))
	imp := &store.SMTPImport{AccountID: e.acc["journal"].ID, Label: "piler", Format: "eml", Source: "/import/piler"}
	e.check("journal import", e.store.CreateSMTPImport(e.ctx, imp))
	jfolders, _, err := archive.JournalImportFolders("eml", jdir)
	e.check("journal import", err)
	jr, err := e.importer().ImportJournal(e.ctx, e.acc["journal"], imp, jfolders)
	e.check("journal import", err)
	if jr.Status != "ok" || jr.Total().Added != 1 {
		t.Fatalf("journal import: %s %+v", jr.Status, jr.Total())
	}
	// Exchange Online journal reports.
	e.exchange(dir)
	// Fill, one-time and then recurring.
	e.fill()
	// SMTP: into one account, a retry that adds a recipient, and the same
	// message into a second account.
	for _, d := range []struct {
		acc   string
		rcpts []string
	}{
		{"smtp", []string{mkEnvRcpt + "smtp@example.com"}},
		{"smtp", []string{mkEnvRcpt + "smtp@example.com", "zweite@example.com"}},
		{"smtptwo", []string{mkEnvRcpt + "smtp@example.com"}},
	} {
		meta, err := archive.PutMeta(e.ctx, e.store, e.blobs, bytes.NewReader(markerRaw("smtp", contentDate)), e.acc[d.acc].ID, true)
		e.check("smtp", err)
		env := store.Envelope{MailFrom: mkEnvFrom + "smtp@example.com", RcptTo: d.rcpts, ReceivedAt: importStart, HELO: mkHELO + "smtp"}
		_, err = e.store.ReceiveMessage(e.ctx, e.acc[d.acc].ID, meta, env, func() bool { return true })
		e.check("smtp", err)
	}
	// Attachment text of every message with an attachment.
	e.attachmentTexts()
}

func (e *contentEnv) exchange(dir string) {
	t := e.t
	t.Helper()
	acc := e.acc["exchange"]
	local, hash, hint, err := auth.NewJournalAddressSecret()
	e.check("journal address", err)
	_, _, err = e.store.CreateSMTPCredential(e.ctx, acc.Ref(), store.NewSMTPCredential{Kind: store.SMTPKindJournal, Hash: hash, Hint: hint, Now: time.Now()})
	e.check("journal address", err)
	report := jreporttest.BuildTo(local+"@archive.test", "Sender: "+mkEnvFrom+"exchange@example.com\r\nSubject: "+mkSubject+"exchange\r\n"+
		"To: "+mkEnvRcpt+"exchange@example.com\r\n", string(markerRaw("exchange", contentDate)), "", true)
	path := filepath.Join(dir, "alternate.mbox")
	writeFile(t, path, append([]byte("From MAILER-DAEMON Wed Dec  2 10:00:00 2026\n"), append(lf(report), '\n')...))
	folders, _, err := archive.JournalImportFolders("mbox", path)
	e.check("exchange import", err)
	r, err := e.importer().ImportExchangeReports(e.ctx, acc, folders)
	e.check("exchange import", err)
	if len(r.Skips) != 0 {
		t.Fatalf("exchange import skipped %+v", r.Skips)
	}
}

func (e *contentEnv) fill() {
	t := e.t
	t.Helper()
	acc := e.acc["fill"]
	fill := &store.Fill{AccountID: acc.ID, Host: e.host, Port: e.port, TLSMode: store.TLSModeNone, Username: "zfill", Cutoff: &fillCutoff}
	seal := func(id int64) ([]byte, error) { return archive.SealFillPassword(e.sealer, id, "pw-f") }
	e.check("fill", e.store.CreateFill(e.ctx, fill, seal))
	got, err := e.filler().Run(e.ctx, fill.ID)
	e.check("fill", err)
	if got.Status != store.FillOK || folderOf(got, "INBOX").Counts.Imported != 1 {
		t.Fatalf("one-time fill %+v", got)
	}
	e.check("fill", e.store.SetFillRecurring(e.ctx, fill.ID, nil, nil, seal))
	got = runFill(t, e.recurringFiller(&clock{now: fillCutoff.Add(30 * 24 * time.Hour)}), fill.ID)
	if got.Status != store.FillOK || folderOf(got, "INBOX").Counts.Imported != 1 {
		t.Fatalf("recurring fill %+v", got)
	}
}

// attachmentTexts runs the attachment jobs until none is due, with an
// extractor that answers a text and a failed part.
func (e *contentEnv) attachmentTexts() {
	t := e.t
	t.Helper()
	x := &fakeExtractor{fn: func(_ context.Context, subject string) ([]attachtext.Result, error) {
		tag := strings.TrimPrefix(subject, mkSubject)
		return []attachtext.Result{
			{Part: 2, Filename: mkPart + tag + ".pdf", Status: attachtext.StatusOK, Text: "Zahlungserinnerung " + mkText + tag},
			{Part: 3, Filename: "leer.pdf", Status: attachtext.StatusFailed},
		}, nil
	}}
	reg := &jobs.Registry{}
	e.check("attachment text", (&archive.AttachmentIndexer{Store: e.store, Blobs: e.blobs, Extractor: x, Logger: e.logger()}).Register(reg))
	done := make(chan error, 1)
	go func() {
		done <- (&jobs.Pool{Store: e.store, Kinds: reg, Workers: 1, Logger: e.logger(), UntilIdle: true}).Run(e.ctx)
	}()
	select {
	case err := <-done:
		e.check("attachment text", err)
	case <-time.After(testwait.Limit(t)):
		t.Fatal("the attachment jobs did not finish")
	}
	if n := len(x.calls()); n != 10 {
		t.Fatalf("%d messages extracted, want 10", n)
	}
	e.conn(func(c *pgx.Conn) {
		var failed int
		if err := c.QueryRow(e.ctx, `SELECT count(*) FROM jobs WHERE state <> 'done'`).Scan(&failed); err != nil || failed != 0 {
			t.Fatalf("%d jobs not done: %v", failed, err)
		}
	})
}

// reindex sets every row back to index version 0 and runs reindex.
func (e *contentEnv) reindex() {
	t := e.t
	t.Helper()
	e.conn(func(c *pgx.Conn) {
		if _, err := c.Exec(e.ctx, `UPDATE messages SET index_version = 0`); err != nil {
			t.Fatal(err)
		}
	})
	n, err := archive.Reindex(e.ctx, e.store, e.blobs, e.logger())
	e.check("reindex", err)
	if n != 10 {
		t.Fatalf("reindexed %d messages, want 10", n)
	}
}

func (e *contentEnv) conn(fn func(*pgx.Conn)) {
	e.t.Helper()
	c, err := pgx.Connect(e.ctx, e.dbURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = c.Close(e.ctx) }()
	fn(c)
}

// accountData is what an account's store holds, per message hash.
type accountData struct {
	rows      map[string]storetest.MessageRow
	texts     map[string][]storetest.AttachmentRow
	envelopes map[string][]storetest.EnvelopeRow
}

func (e *contentEnv) data(name string) accountData {
	t := e.t
	t.Helper()
	st, err := e.store.AccountStoreID(e.ctx, e.acc[name].ID)
	if err != nil {
		t.Fatal(err)
	}
	d := accountData{rows: map[string]storetest.MessageRow{}, texts: map[string][]storetest.AttachmentRow{}, envelopes: map[string][]storetest.EnvelopeRow{}}
	for _, r := range storetest.Messages(t, e.dbURL, e.keys, st) {
		d.rows[r.SHA256] = r
		d.texts[r.SHA256] = storetest.AttachmentTexts(t, e.dbURL, e.keys, st, r.SHA256)
	}
	e.conn(func(c *pgx.Conn) {
		rows, err := c.Query(e.ctx, `SELECT l.id, l.message_sha256 FROM message_locations l JOIN folders f ON f.id = l.folder_id
			WHERE f.account_id = $1 ORDER BY l.id`, e.acc[name].ID)
		if err != nil {
			t.Fatal(err)
		}
		type loc struct {
			id  int64
			sha string
		}
		var locs []loc
		for rows.Next() {
			var l loc
			if err := rows.Scan(&l.id, &l.sha); err != nil {
				t.Fatal(err)
			}
			locs = append(locs, l)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, l := range locs {
			if env, ok := storetest.Envelope(t, e.dbURL, e.keys, l.id); ok {
				env.Location = 0
				d.envelopes[l.sha] = append(d.envelopes[l.sha], env)
			}
		}
	})
	return d
}

// sealedMetas returns the sealed_meta of every row, by store and hash.
func (e *contentEnv) sealedMetas() map[string][]byte {
	out := map[string][]byte{}
	e.conn(func(c *pgx.Conn) {
		rows, err := c.Query(e.ctx, `SELECT store_id || ' ' || sha256, sealed_meta FROM messages`)
		if err != nil {
			e.t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				k string
				v []byte
			)
			if err := rows.Scan(&k, &v); err != nil {
				e.t.Fatal(err)
			}
			out[k] = v
		}
	})
	return out
}

// TestContentWritePaths: IMAP sync, import (mbox, Maildir, EML), journal
// import, the Exchange Online import, a one-time and a recurring fill,
// SMTP into one account with a retry that merges recipients and into a
// second account, attachment text and reindex, each into an encrypted
// account and into a plaintext one:
//   - every row, attachment text and envelope of the encrypted accounts is
//     sealed with no plaintext column set, and opens to exactly the
//     plaintext accounts' columns; the plaintext accounts' rows stay
//     plaintext;
//   - reindex seals every row again (each sealed_meta changes);
//   - the marker test: none of the seeded words is found in any table
//     (COPY … TO STDOUT), as hex, lexeme or 3-character prefix, nor in a
//     decoded bytea value, nor in the logs or errors.
//
// The marker scan runs after the writes, before anything opens a sealed
// value, and again after the reindex.
//
// Counter-proofs: write the subject in plaintext as well (the sealed
// insert with a subject): the form CHECK refuses the row and the test
// fails at "sync". Tokens written as the raw lexemes and words
// (Indexer.Token returning its word): the marker scan names messages,
// attachment_texts and envelopes ("marker", "lexeme" and "prefix"). A
// sealed_meta that holds the header and the record without the cipher:
// the scan names messages (the hex of the bytea). The HELO written as a
// raw token into the sealed envelope's rcpt_tokens: the scan names
// envelopes.
func TestContentWritePaths(t *testing.T) {
	enc, plain := newContentEnv(t, true), newContentEnv(t, false)
	for _, e := range []*contentEnv{enc, plain} {
		e.runAll()
	}
	tags := append(slices.Clone(contentPaths), "recur")
	scan := func(when string) {
		t.Helper()
		extra := map[string]string{"logs": enc.logs.String(), "errors": strings.Join(enc.errs, "\n")}
		if hits := storetest.FindMarkers(t, enc.dbURL, contentMarkers(tags...), extra); len(hits) > 0 {
			t.Fatalf("markers found %s: %v", when, hits)
		}
	}
	scan("after the writes")
	before := enc.sealedMetas()
	for _, e := range []*contentEnv{enc, plain} {
		e.reindex()
	}
	for k, v := range enc.sealedMetas() {
		if bytes.Equal(v, before[k]) {
			t.Errorf("row %s was not sealed again by reindex", k)
		}
	}
	scan("after the reindex")
	// The scan itself finds them where they are: in the plaintext
	// database.
	if hits := storetest.FindMarkers(t, plain.dbURL, contentMarkers(tags...), nil); len(hits) == 0 {
		t.Fatal("the marker scan finds nothing in the plaintext database")
	}
	for _, name := range contentPaths {
		got, want := enc.data(name), plain.data(name)
		if len(got.rows) == 0 || len(got.rows) != len(want.rows) {
			t.Fatalf("%s: %d sealed rows, %d plaintext rows", name, len(got.rows), len(want.rows))
		}
		for sha, w := range want.rows {
			g, ok := got.rows[sha]
			if !ok {
				t.Fatalf("%s: no sealed row %s", name, sha)
			}
			if w.CryptVersion != 0 || g.CryptVersion != 1 {
				t.Fatalf("%s: forms %d and %d", name, g.CryptVersion, w.CryptVersion)
			}
			if fmt.Sprint(g.Plain) != fmt.Sprint(storetest.MessageContent{}) || len(g.Tokens) == 0 || g.IDTag == "" {
				t.Errorf("%s: sealed row %+v", name, g)
			}
			gc := g.Content
			gc.Preview = ""
			if fmt.Sprintf("%q %v", gc, g.HasAttachment) != fmt.Sprintf("%q %v", w.Content, w.HasAttachment) {
				t.Errorf("%s: sealed\n%q\nplaintext\n%q", name, gc, w.Content)
			}
			if !strings.Contains(w.Content.Subject, mkSubject) || !strings.Contains(w.Content.MessageID, mkMsgID) ||
				!strings.Contains(w.Content.Body, mkBody) || !slices.ContainsFunc(w.Content.AttachmentNames, func(s string) bool { return strings.Contains(s, mkFile) }) {
				t.Errorf("%s: the markers were not seeded: %q", name, w.Content)
			}
			gt, wt := got.texts[sha], want.texts[sha]
			if len(wt) != 2 || len(gt) != 2 {
				t.Fatalf("%s: attachment texts %d and %d", name, len(gt), len(wt))
			}
			for i := range wt {
				if gt[i].CryptVersion != 1 || wt[i].CryptVersion != 0 || gt[i].Filename != wt[i].Filename || gt[i].Text != wt[i].Text ||
					gt[i].HasText != wt[i].HasText || gt[i].Status != wt[i].Status {
					t.Errorf("%s: attachment text %+v, plaintext %+v", name, gt[i], wt[i])
				}
			}
			ge, we := got.envelopes[sha], want.envelopes[sha]
			if len(ge) != len(we) {
				t.Fatalf("%s: %d sealed envelopes, %d plaintext", name, len(ge), len(we))
			}
			for i := range we {
				if ge[i].CryptVersion != 1 || we[i].CryptVersion != 0 || ge[i].MailFrom != we[i].MailFrom || ge[i].HELO != we[i].HELO ||
					!slices.Equal(ge[i].RcptTo, we[i].RcptTo) || len(ge[i].Tokens) == 0 {
					t.Errorf("%s: envelope %+v, plaintext %+v", name, ge[i], we[i])
				}
			}
		}
	}
	if e := plain.data("smtp").envelopes; len(e) != 1 {
		t.Fatalf("smtp envelopes %+v", e)
	} else {
		for _, env := range e {
			if len(env) != 1 || !slices.Equal(env[0].RcptTo, []string{mkEnvRcpt + "smtp@example.com", "zweite@example.com"}) {
				t.Fatalf("merged envelope %+v", env)
			}
		}
	}
	if e := plain.data("exchange").envelopes; len(e) != 1 {
		t.Fatalf("exchange envelopes %+v", e)
	}
	enc.conn(func(c *pgx.Conn) {
		var plainRows int
		if err := c.QueryRow(enc.ctx, `SELECT (SELECT count(*) FROM messages WHERE crypt_version = 0) +
			(SELECT count(*) FROM attachment_texts WHERE crypt_version = 0) + (SELECT count(*) FROM envelopes WHERE crypt_version = 0)`).Scan(&plainRows); err != nil {
			t.Fatal(err)
		}
		if plainRows != 0 {
			t.Fatalf("%d plaintext rows in the encrypted database", plainRows)
		}
	})
}
