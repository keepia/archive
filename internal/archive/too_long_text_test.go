package archive_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/mime/mimetest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// A mail whose words do not fit into the search index (SQLSTATE 54000,
// "string is too long for tsvector") is archived like any other, on every
// path (internal/store/fittext.go). Before, it stopped its folder, import,
// fill or job. Each test runs with an account without encryption, whose text
// is shortened, and with an encrypted one, whose text stays whole while some
// words get no token.

// tooLong is the text of one kind of account.
type tooLong struct {
	name string
	keys *contentcrypt.Keys // of an encrypted account, or nil
	text string
}

func eachTooLong(t *testing.T, run func(t *testing.T, c tooLong)) {
	for _, c := range []tooLong{
		{name: "plaintext", text: mimetest.TooLong(250_000)},
		{name: "encrypted", text: mimetest.Codes(mimetest.ManyCodes), keys: storetest.ContentKeys(t)},
	} {
		t.Run(c.name, func(t *testing.T) { run(t, c) })
	}
}

// mail is a message with the text as its body.
func (c tooLong) mail(id string) []byte {
	return []byte("Message-ID: <" + id + "@example.com>\r\nFrom: sender@example.com\r\nSubject: " + id +
		"\r\nDate: Mon, 5 Oct 2026 10:00:00 +0000\r\n\r\n" + strings.ReplaceAll(c.text, "\n", "\r\n"))
}

// seal makes the account an encrypted one, before its first message.
func (c tooLong) seal(t *testing.T, st *store.Store, url string, account int64) {
	t.Helper()
	if c.keys != nil {
		st.SetContentKeys(c.keys)
		storetest.SetContentState(t, url, account, store.ContentOn)
	}
}

// word is a word of the text that search finds in both kinds of account: the
// first letters up to a hyphen or blank. The whole first code will not do:
// an encrypted row leaves out the longest words, and which of the equally
// long codes these are depends on the random content key.
func (c tooLong) word() string {
	return strings.FieldsFunc(c.text, func(r rune) bool { return r < 'a' })[0]
}

// check fails unless got is what the archive keeps of the text.
func (c tooLong) check(t *testing.T, what, got string) {
	t.Helper()
	got, want := strings.Join(strings.Fields(got), " "), strings.Join(strings.Fields(c.text), " ")
	if !strings.HasPrefix(want, got) || len(got) < 64<<10 || (c.keys != nil) != (len(got) == len(want)) {
		t.Errorf("%s: %d of %d bytes, a start of it: %v", what, len(got), len(want), strings.HasPrefix(want, got))
	}
}

// checkStored fails unless the account's store holds exactly the subjects,
// with the text in each message named BAD, sealed in an encrypted account.
func (c tooLong) checkStored(t *testing.T, url string, account int64, subjects ...string) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var sid int64
	if err := conn.QueryRow(context.Background(), `SELECT store_id FROM accounts WHERE id = $1`, account).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, s := range subjects {
		want[s] = true
	}
	rows := storetest.Messages(t, url, c.keys, sid)
	for _, m := range rows {
		if !want[m.Content.Subject] || (m.CryptVersion != 0) != (c.keys != nil) {
			t.Errorf("message %q, version %d", m.Content.Subject, m.CryptVersion)
		}
		if m.Content.Subject == "BAD" {
			c.check(t, "body", m.Content.Body)
		}
	}
	if len(rows) != len(want) {
		t.Errorf("%d messages, want %v", len(rows), subjects)
	}
}

// TestStoppedFolderResumes: a folder stopped at such a mail goes on by
// itself: one sync stores it and all mail after it. So does a folder from the
// start, with the mail in the middle of a batch.
//
// Counter-proofs: drop fitMessages from saveBatch (plaintext), or the cap
// from tokenSet.list (encrypted): the folder stays at UID 4 with 54000.
func TestStoppedFolderResumes(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		for _, stopped := range []bool{true, false} {
			t.Run(fmt.Sprintf("stopped=%v", stopped), func(t *testing.T) {
				u := imapmemserver.NewUser("alice", "secret")
				imaptest.CreateMailboxes(t, u, "INBOX")
				f := newFixture(t, u)
				f.syncer.BatchSize = 100
				f.addAccount("alice", "alice", "secret")
				acc, err := f.account("alice")
				if err != nil {
					t.Fatal(err)
				}
				c.seal(t, f.store, f.dbURL, acc.ID)
				var all []string
				add := func(from, to int) {
					for i := from; i <= to; i++ {
						id, raw := fmt.Sprintf("m%d", i), rawMessage(fmt.Sprintf("m%d", i), fmt.Sprintf("m%d", i))
						if i == 5 {
							id, raw = "BAD", c.mail("BAD")
						}
						all = append(all, id)
						imaptest.Append(t, u, "INBOX", raw)
					}
				}
				add(1, 4)
				rest := 9
				if stopped {
					expectResult(t, f.sync()["alice"], 4, 4)
					if got := f.lastUID(acc, "INBOX"); got != 4 {
						t.Fatalf("last UID %d", got)
					}
					rest = 5
				}
				add(5, 9)
				expectResult(t, f.sync()["alice"], rest, rest)
				if got := f.lastUID(acc, "INBOX"); got != 9 {
					t.Errorf("last UID %d", got)
				}
				c.checkStored(t, f.dbURL, acc.ID, all...)
				expectResult(t, f.sync()["alice"], 0, 0)
			})
		}
	})
}

// TestTooLongImport: imports from EML files, an mbox and into a journal
// archive take such a mail and those around it.
//
// Counter-proofs: as TestStoppedFolderResumes; the journal: drop the check in
// saveIntoJournal.
func TestTooLongImport(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		for _, format := range []string{"eml", "mbox", "journal"} {
			t.Run(format, func(t *testing.T) {
				f := newFixture(t)
				im := &archive.Importer{Store: f.store, Blobs: f.blobs, Logger: quiet, BatchSize: 100, Now: func() time.Time { return importStart }}
				raw := map[string]string{"1.eml": string(rawMessage("m1", "m1")), "2.eml": string(c.mail("BAD")), "3.eml": string(rawMessage("m3", "m3"))}
				src := t.TempDir()
				if format == "mbox" {
					var b strings.Builder
					for _, n := range []string{"1.eml", "2.eml", "3.eml"} {
						b.WriteString("From a@example.com Mon Oct  5 10:00:00 2026\n" + strings.ReplaceAll(raw[n], "\r\n", "\n") + "\n\n")
					}
					src = filepath.Join(src, "box.mbox")
					if err := os.WriteFile(src, []byte(b.String()), 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					writeEML(t, src, raw, time.Now())
				}
				var acc *store.Account
				var res *archive.ImportResult
				if format == "journal" {
					acc = f.smtpAccount()
					c.seal(t, f.store, f.dbURL, acc.ID)
					imp := &store.SMTPImport{AccountID: acc.ID, Label: "old", Format: "eml", Source: "/import/old"}
					if err := f.store.CreateSMTPImport(f.ctx, imp); err != nil {
						t.Fatal(err)
					}
					folders, _, err := archive.JournalImportFolders("eml", src)
					if err != nil {
						t.Fatal(err)
					}
					if res, err = im.ImportJournal(f.ctx, acc, imp, folders); err != nil {
						t.Fatal(err)
					}
				} else {
					acc = &store.Account{Kind: store.KindImport, Name: "old"}
					if err := f.store.CreateAccount(f.ctx, acc); err != nil {
						t.Fatal(err)
					}
					c.seal(t, f.store, f.dbURL, acc.ID)
					folders, _, err := archive.ImportFolders(format, src, "Saved")
					if err != nil {
						t.Fatal(err)
					}
					if res, err = im.Import(f.ctx, acc, folders); err != nil {
						t.Fatal(err)
					}
				}
				if res.Status != "ok" || res.Total().Added != 3 {
					t.Errorf("import %s %+v", res.Status, res.Total())
				}
				c.checkStored(t, f.dbURL, acc.ID, "m1", "BAD", "m3")
			})
		}
	})
}

// TestTooLongFill: a fill of a journal archive from a mailbox takes such a
// mail and ends.
//
// Counter-proof: drop the check in saveIntoJournal (plaintext).
func TestTooLongFill(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		u := imapmemserver.NewUser("alice@example.com", "secret")
		imaptest.CreateMailboxes(t, u, "INBOX")
		for _, raw := range [][]byte{fillMessage("m1"), c.mail("BAD"), fillMessage("m3")} {
			imaptest.AppendAt(t, u, "INBOX", raw, fillCutoff.Add(-48*time.Hour))
		}
		f := newFixture(t, u)
		acc := f.smtpAccount()
		c.seal(t, f.store, f.dbURL, acc.ID)
		fill := f.createFill(acc, "secret")
		filler := f.filler()
		filler.BatchSize = 100
		got, err := filler.Run(f.ctx, fill.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ff := folderOf(got, "INBOX"); got.Status != "ok" || !ff.Done || ff.LastUID != 3 {
			t.Errorf("fill %s %q, folder %+v", got.Status, got.Error, ff)
		}
		c.checkStored(t, f.dbURL, acc.ID, "m1", "BAD", "m3")
	})
}

// TestTooLongReindex: reindex indexes such a mail and goes on.
//
// Counter-proof: drop the check from SetIndexData (plaintext).
func TestTooLongReindex(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		e := newReindexEnvStores(t, false)
		c.seal(t, e.st, e.url, e.account)
		for _, raw := range [][]byte{rawMessage("m1", "m1"), c.mail("BAD"), rawMessage("m3", "m3")} {
			sha := e.store(string(raw))
			if c.keys == nil {
				e.legacy(sha)
			}
		}
		if _, err := e.conn.Exec(e.ctx, `UPDATE messages SET index_version = 0`); err != nil {
			t.Fatal(err)
		}
		if n := e.reindex(); n != 3 {
			t.Errorf("%d messages indexed", n)
		}
		if n := e.reindex(); n != 0 {
			t.Errorf("%d messages indexed again", n)
		}
		c.checkStored(t, e.url, e.account, "m1", "BAD", "m3")
		if n := e.search(store.SearchFilter{Query: c.word()}); n != 1 {
			t.Errorf("a word of the text finds %d messages", n)
		}
	})
}

// attached is a message with the text as an attachment only.
func (c tooLong) attached(id string) string {
	enc := base64.StdEncoding.EncodeToString([]byte(c.text))
	var w strings.Builder
	for len(enc) > 76 {
		w.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	return "Message-ID: <" + id + "@example.com>\r\nFrom: sender@example.com\r\nSubject: " + id +
		"\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nsee attachment\r\n--b\r\nContent-Type: text/plain; charset=utf-8\r\n" +
		"Content-Disposition: attachment; filename=\"log.txt\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" + w.String() + enc + "\r\n--b--\r\n"
}

// checkAttachment fails unless part of sha's only copy holds the text, said
// to be cut in a plaintext account.
func (c tooLong) checkAttachment(e *reindexEnv, sha string, part int) {
	e.t.Helper()
	var sid int64
	if err := e.conn.QueryRow(e.ctx, `SELECT store_id FROM messages WHERE sha256 = $1`, sha).Scan(&sid); err != nil {
		e.t.Fatal(err)
	}
	want := attachtext.StatusTruncated
	if c.keys != nil {
		want = attachtext.StatusOK
	}
	for _, a := range storetest.AttachmentTexts(e.t, e.url, c.keys, sid, sha) {
		if a.Part == part {
			if a.Status != string(want) || (a.CryptVersion != 0) != (c.keys != nil) {
				e.t.Errorf("part %d: %s, version %d", part, a.Status, a.CryptVersion)
			}
			c.check(e.t, "attachment", a.Text)
			if n := e.search(store.SearchFilter{Query: c.word()}); n != 1 {
				e.t.Errorf("a word of the text finds %d messages", n)
			}
			return
		}
	}
	e.t.Errorf("no text of part %d", part)
}

// TestTooLongAttachment: the job of a mail with such an attachment stores its
// text and is done at the first attempt.
//
// Counter-proof: drop fitAttachments from saveAttachmentTexts (plaintext):
// the job waits with "db 54000".
func TestTooLongAttachment(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		e := newReindexEnvStores(t, false)
		c.seal(t, e.st, e.url, e.account)
		x := attachtext.New(e.log)
		t.Cleanup(func() { _ = x.Close() })
		sha := e.store(c.attached("att"))
		e.work(e.indexer(x), 1)
		if state, _, lastErr := e.job(sha); state != store.JobDone || lastErr != "" {
			t.Errorf("job %s %q", state, lastErr)
		}
		c.checkAttachment(e, sha, 1)
	})
}

// TestTooLongOCR: the same for text OCR recognised.
//
// Counter-proof: drop fitAttachments from SaveAttachmentOCR (plaintext).
func TestTooLongOCR(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		e := newReindexEnvStores(t, false)
		c.seal(t, e.st, e.url, e.account)
		sha := e.store(withScan("scan", "x"))
		ix := e.ocrIndexer(noTextPDF(), &fakeOCR{fn: func(context.Context, string, []int, int) ([]attachtext.Result, error) {
			return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusOK, Text: c.text, PDF: true}}, nil
		}})
		e.work(ix, 1)
		e.workOCR(ix)
		if state, _, lastErr := e.ocrJob(sha); state != store.JobDone || lastErr != "" {
			t.Errorf("job %s %q", state, lastErr)
		}
		c.checkAttachment(e, sha, 1)
	})
}

// TestTooLongOfficeAdded: the same for an Office text added to a copy
// indexed before Office files were read.
//
// Counter-proof: drop fitAttachments from saveAttachmentTexts (plaintext).
func TestTooLongOfficeAdded(t *testing.T) {
	eachTooLong(t, func(t *testing.T, c tooLong) {
		e := newReindexEnvStores(t, false)
		c.seal(t, e.st, e.url, e.account)
		sha := e.store(withPDF("office", "x"))
		results := []attachtext.Result{{Part: 1, Filename: "Rechnung.pdf", Status: attachtext.StatusOK, Text: "Rechnung", PDF: true}}
		ix := e.indexer(&fakeExtractor{fn: func(context.Context, string) ([]attachtext.Result, error) { return results, nil }})
		e.work(ix, 1)
		if _, err := e.conn.Exec(e.ctx, `UPDATE attachment_index_state SET version = 1`); err != nil {
			t.Fatal(err)
		}
		results = append(results, attachtext.Result{Part: 2, Filename: "Liste.docx", Status: attachtext.StatusOK, Text: c.text, Office: true})
		e.backfill()
		e.work(ix, 1)
		if state, _, lastErr := e.job(sha); state != store.JobDone || lastErr != "" {
			t.Errorf("job %s %q", state, lastErr)
		}
		c.checkAttachment(e, sha, 2)
	})
}

// TestTooLongKnown: a message a store holds already is not checked again and
// keeps its text when another account of the store gets it.
//
// Counter-proof: drop the test of Known from fitMessages: more than one
// check.
func TestTooLongKnown(t *testing.T) {
	c := tooLong{text: mimetest.TooLong(250_000)}
	f := newFixture(t, imapmemserver.NewUser("nobody", "secret"))
	f.sharedOwner()
	var folders []int64
	var accounts []*store.Account
	for _, name := range []string{"a", "b"} {
		f.addAccount(name, name, "secret")
		acc, err := f.account(name)
		if err != nil {
			t.Fatal(err)
		}
		fo, err := f.store.GetOrCreateFolder(f.ctx, acc.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		folders, accounts = append(folders, fo.ID), append(accounts, acc)
	}
	checks, first := 0, 0
	f.store.OnFitCheck(func() { checks++ })
	for i, fo := range folders {
		meta, err := archive.PutMeta(f.ctx, f.store, f.blobs, strings.NewReader(string(c.mail("BAD"))), accounts[i].ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Known != (i > 0) {
			t.Fatalf("account %d: known %v", i, meta.Known)
		}
		// As a caller that has the text at hand anyway.
		meta.BodyText = c.text
		if _, err := f.store.SaveBatch(f.ctx, fo, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: fo, UIDValidity: 1, UID: 1}}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = checks
		}
	}
	if first == 0 || checks != first {
		t.Errorf("%d checks for the first account, %d in all", first, checks)
	}
	c.checkStored(t, f.dbURL, accounts[0].ID, "BAD")
}
