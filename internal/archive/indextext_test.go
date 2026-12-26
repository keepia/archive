package archive_test

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/mime/mimetest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// TestStoredTextHasNoLongRun: every way text reaches the search index
// stores it prepared (mime.IndexText), into plaintext and into encrypted
// accounts: the bodies of IMAP sync, the imports, the journal and Exchange
// Online imports, both fills, SMTP and reindex, and the texts of a text
// attachment and of a recognised scan. It reads what is stored, opened
// where it is sealed.
//
// Counter-proofs: mime.Index only truncates: every path fails, before and
// after the reindex. Drop the prepare call in attachtext.Message or in
// attachtext.OCR: "lang.txt" or "scan.pdf" fails.
func TestStoredTextHasNoLongRun(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(map[bool]string{false: "plaintext", true: "encrypted"}[encrypted], func(t *testing.T) {
			e := newContentEnv(t, encrypted)
			e.runAll()
			bodies := func(when string) {
				t.Helper()
				for _, name := range contentPaths {
					rows := e.data(name).rows
					if len(rows) == 0 {
						t.Errorf("%s, %s: no message", when, name)
					}
					for _, r := range rows {
						if m := mimetest.Unsafe(r.Content.Body); m != "" {
							t.Errorf("%s, %s: the stored text has %q", when, name, m)
						}
						if got := strings.ReplaceAll(r.Content.Body, " ", ""); !strings.Contains(got, longRun+"<!--Ende") {
							t.Errorf("%s, %s: the stored text lost the run: %q", when, name, got)
						}
					}
				}
			}
			bodies("saved")
			if !encrypted { // so that reindex has to write the text again
				e.conn(func(c *pgx.Conn) {
					if _, err := c.Exec(e.ctx, `UPDATE messages SET body_text = 'alt'`); err != nil {
						t.Fatal(err)
					}
				})
			}
			e.reindex()
			bodies("reindexed")

			sha := e.receiveLongAttachments()
			e.extractForReal()
			texts := e.data("smtp").texts[sha]
			if len(texts) != 2 {
				t.Fatalf("attachment texts %+v", texts)
			}
			for i, want := range []string{longRun + "<!--Ende", "Rechnungsbetrag<!--"} {
				a := texts[i]
				if a.Status != string(attachtext.StatusOK) || !strings.Contains(strings.ReplaceAll(a.Text, " ", ""), want) {
					t.Errorf("%s: %s, %q", a.Filename, a.Status, a.Text)
				}
				if m := mimetest.Unsafe(a.Text); m != "" {
					t.Errorf("%s: the stored text has %q", a.Filename, m)
				}
			}
		})
	}
}

// receiveLongAttachments delivers a mail with a text attachment that has a
// long run and a scan that shows "<!--" into the smtp account.
func (e *contentEnv) receiveLongAttachments() (sha string) {
	e.t.Helper()
	part := func(ctype, name string, data []byte) string {
		return "--b\r\nContent-Type: " + ctype + "\r\nContent-Disposition: attachment; filename=\"" + name + "\"\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(data) + "\r\n"
	}
	raw := "Subject: Anhang\r\nDate: " + contentDate + "\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nSiehe Anhang.\r\n" +
		part("text/plain", "lang.txt", []byte("Anfang "+longRun+" <!-- Ende")) +
		part("application/pdf", "scan.pdf", pdftest.Scan("Rechnungsbetrag <!-- Kundennummer")) + "--b--\r\n"
	meta, err := archive.PutMeta(e.ctx, e.store, e.blobs, strings.NewReader(raw), e.acc["smtp"].ID, true)
	e.check("smtp", err)
	env := store.Envelope{MailFrom: "x@example.com", RcptTo: []string{"y@example.com"}, ReceivedAt: importStart, HELO: "mx.example.com"}
	_, err = e.store.ReceiveMessage(e.ctx, e.acc["smtp"].ID, meta, env, func() bool { return true })
	e.check("smtp", err)
	return meta.SHA256
}

// extractForReal runs the attachment jobs and then the OCR jobs with the
// real extractor until none is due.
func (e *contentEnv) extractForReal() {
	e.t.Helper()
	ex := attachtext.New(e.logger())
	e.t.Cleanup(func() { _ = ex.Close() })
	x := &archive.AttachmentIndexer{Store: e.store, Blobs: e.blobs, Extractor: ex, OCR: true, OCRExtractor: ex, Logger: e.logger()}
	for _, register := range []func(*jobs.Registry) error{x.Register, x.RegisterOCR} {
		reg := &jobs.Registry{}
		e.check("attachment text", register(reg))
		done := make(chan error, 1)
		go func() {
			done <- (&jobs.Pool{Store: e.store, Kinds: reg, Workers: 1, Logger: e.logger(), UntilIdle: true}).Run(e.ctx)
		}()
		select {
		case err := <-done:
			e.check("attachment text", err)
		case <-time.After(testwait.Limit(e.t)):
			e.t.Fatal("the attachment jobs did not finish")
		}
	}
}
