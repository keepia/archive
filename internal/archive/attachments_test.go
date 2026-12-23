package archive_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// fakeExtractor records the subjects of the messages it was given, and
// the options, and answers with fn.
type fakeExtractor struct {
	mu       sync.Mutex
	subjects []string
	opts     []attachtext.Options
	fn       func(ctx context.Context, subject string) ([]attachtext.Result, error)
}

func (f *fakeExtractor) Message(ctx context.Context, r io.Reader, opts attachtext.Options) ([]attachtext.Result, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	subject := ""
	for _, l := range strings.Split(string(raw), "\r\n") {
		if s, ok := strings.CutPrefix(l, "Subject: "); ok {
			subject = s
			break
		}
	}
	f.mu.Lock()
	f.subjects = append(f.subjects, subject)
	f.opts = append(f.opts, opts)
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(ctx, subject)
	}
	return []attachtext.Result{{Part: 1, Filename: "a.pdf", Status: attachtext.StatusOK, Text: "text of " + subject}}, nil
}

func (f *fakeExtractor) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.subjects...)
}

// options returns the options of each call, in call order.
func (f *fakeExtractor) options() []attachtext.Options {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]attachtext.Options(nil), f.opts...)
}

func (e *reindexEnv) indexer(x archive.AttachmentExtractor) *archive.AttachmentIndexer {
	return &archive.AttachmentIndexer{Store: e.st, Blobs: e.blobs, Extractor: x, Logger: e.log}
}

// work runs the attachment kinds until none is due.
func (e *reindexEnv) work(x *archive.AttachmentIndexer, workers int) {
	e.t.Helper()
	reg := &jobs.Registry{}
	if err := x.Register(reg); err != nil {
		e.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- (&jobs.Pool{Store: e.st, Kinds: reg, Workers: workers, Logger: e.log, UntilIdle: true}).Run(e.ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			e.t.Fatal(err)
		}
	case <-time.After(testwait.Limit(e.t)):
		e.t.Fatal("the pool did not finish")
	}
}

func (e *reindexEnv) backfill() {
	e.t.Helper()
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentBackfillJob()}, false); err != nil {
		e.t.Fatal(err)
	}
}

func (e *reindexEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.conn.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// job is the attachment_text job of the only copy of sha that has one.
func (e *reindexEnv) job(sha string) (state string, priority int, lastErr string) {
	e.t.Helper()
	return e.jobOf(`(message_sha256 = $1 OR message_sha256 IS NULL AND key = $1)`, sha)
}

// jobIn is the attachment_text job of sha's copy in the store of
// folder's account (#35).
func (e *reindexEnv) jobIn(folder int64, sha string) (state string, priority int, lastErr string) {
	e.t.Helper()
	return e.jobOf(`message_sha256 = $1 AND store_id = (SELECT a.store_id FROM folders f JOIN accounts a ON a.id = f.account_id WHERE f.id = $2)`, sha, folder)
}

func (e *reindexEnv) jobOf(where string, args ...any) (state string, priority int, lastErr string) {
	e.t.Helper()
	var le *string
	var n int
	if err := e.conn.QueryRow(e.ctx, `SELECT state, priority, last_error, count(*) OVER () FROM jobs WHERE kind = 'attachment_text' AND `+where, args...).
		Scan(&state, &priority, &le, &n); err != nil {
		e.t.Fatal(err)
	}
	if n != 1 {
		e.t.Fatalf("%d jobs for %v", n, args)
	}
	if le != nil {
		lastErr = *le
	}
	return state, priority, lastErr
}

func withPDF(subject, text string) string {
	return fmt.Sprintf("Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nSiehe Anhang.\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"Rechnung.pdf\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%s\r\n--b--\r\n", subject, base64.StdEncoding.EncodeToString(pdftest.Text(text)))
}

// seed inserts n messages with attachments whose files are all hard links
// to the blob of raw (readers open a message by its hash), with sort_at
// from at(i), as an older archive.
func (e *reindexEnv) seed(raw string, n int, at func(i int) time.Time) []string {
	e.t.Helper()
	blob, _, err := e.blobs.Put(strings.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	shas := make([]string, n)
	times := make([]time.Time, n)
	for i := range n {
		shas[i] = fmt.Sprintf("%064x", i+1)
		times[i] = at(i)
		dst := filepath.Join(e.blobs.Root(), filepath.FromSlash(blobstore.RelPath(shas[i])))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			e.t.Fatal(err)
		}
		if err := os.Link(filepath.Join(e.blobs.Root(), filepath.FromSlash(blob.Path)), dst); err != nil {
			e.t.Fatal(err)
		}
	}
	_, err = e.conn.Exec(e.ctx, `INSERT INTO messages (sha256, size, stored_path, subject, sent_at, has_attachment, index_version)
		SELECT s, 100, $3, 'seeded', t, true, 3 FROM unnest($1::text[], $2::timestamptz[]) AS x (s, t)`, shas, times, blobstore.RelPath(blob.SHA256))
	if err != nil {
		e.t.Fatal(err)
	}
	return shas
}

// seedAs inserts one message like seed, with the hash sha.
func (e *reindexEnv) seedAs(sha, raw string, at time.Time) {
	e.t.Helper()
	blob, _, err := e.blobs.Put(strings.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	dst := filepath.Join(e.blobs.Root(), filepath.FromSlash(blobstore.RelPath(sha)))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Link(filepath.Join(e.blobs.Root(), filepath.FromSlash(blob.Path)), dst); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO messages (sha256, size, stored_path, subject, sent_at, has_attachment, index_version)
		VALUES ($1, 100, $2, 'seeded', $3, true, 3)`, sha, blobstore.RelPath(blob.SHA256), at); err != nil {
		e.t.Fatal(err)
	}
}

// End to end with the real extractor: a message stored with a PDF is
// queued for new mail, its PDF text is stored, and a word only in the PDF
// finds the message; the message rows are not written.
func TestAttachmentTextEndToEnd(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withPDF("Ohne Treffer", "Zahlungserinnerung Kundennummer 4711"))
	if state, prio, _ := e.job(sha); state != store.JobQueued || prio != store.PriorityNew {
		t.Fatalf("job %s, priority %d", state, prio)
	}
	if n := e.search(store.SearchFilter{Query: "Zahlungserinnerung"}); n != 0 {
		t.Fatalf("found before extraction: %d", n)
	}
	before := e.count(`SELECT xmin::text::bigint FROM messages WHERE sha256 = $1`, sha)
	ex := attachtext.New(e.log)
	t.Cleanup(func() { _ = ex.Close() })
	x := e.indexer(ex)
	e.work(x, 1)
	if n := e.search(store.SearchFilter{Query: "Zahlungserinnerung"}); n != 1 {
		t.Errorf("found %d by the PDF's text", n)
	}
	if n := e.search(store.SearchFilter{Query: "Zahlungserinnerung Siehe"}); n != 0 {
		t.Errorf("words from the body and the PDF matched together: %d", n)
	}
	if x.Extracted() != 1 {
		t.Errorf("extracted %d", x.Extracted())
	}
	if after := e.count(`SELECT xmin::text::bigint FROM messages WHERE sha256 = $1`, sha); after != before {
		t.Error("the message row was written")
	}
	if state, _, _ := e.job(sha); state != store.JobDone {
		t.Errorf("job %s", state)
	}
}

// withAttachment is a message with a body and one attachment.
func withAttachment(subject, ctype, filename string, data []byte) string {
	return fmt.Sprintf("Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nSiehe Anhang, Rueckfrage erbeten.\r\n"+
		"--b\r\nContent-Type: %s\r\nContent-Disposition: attachment; filename=\"%s\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%s\r\n--b--\r\n", subject, ctype, filename, base64.StdEncoding.EncodeToString(data))
}

// officeFixtures are one Office file per format, each holding one word of
// its own.
func officeFixtures() []struct {
	ctype, name, word string
	data              []byte
} {
	return []struct {
		ctype, name, word string
		data              []byte
	}{
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", "Angebot.docx", "Zebrakarton", officetest.DOCX(officetest.P("Unser Zebrakarton im Angebot"))},
		{"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "Kalkulation.xlsx", "Quokkapreis", officetest.XLSX([]string{"Blatt"}, []string{"<t>Quokkapreis netto</t>"})},
		{"application/vnd.openxmlformats-officedocument.presentationml.presentation", "Vortrag.pptx", "Narwalfolie", officetest.PPTX([]string{"Die Narwalfolie zeigt"}, nil)},
		{"application/vnd.oasis.opendocument.text", "Brief.odt", "Okapibrief", officetest.ODF(officetest.ODT, `<office:text><text:p>Der Okapibrief kommt</text:p></office:text>`, officetest.ODFOptions{})},
		{"application/octet-stream", "Tabelle.ods", "Tapirzelle", officetest.ODF(officetest.ODS, `<office:spreadsheet><table:table table:name="T"><table:table-row><table:table-cell><text:p>Tapirzelle</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet>`, officetest.ODFOptions{})},
		{"application/vnd.oasis.opendocument.presentation", "Folien.odp", "Lemurseite", officetest.ODF(officetest.ODP, `<office:presentation><draw:page><draw:frame><draw:text-box><text:p>Lemurseite eins</text:p></draw:text-box></draw:frame></draw:page></office:presentation>`, officetest.ODFOptions{})},
	}
}

// End to end with the real extractor (#127): one message per Office
// format; a word only in the attachment finds the message, and the row
// names the attachment, with a marked snippet from its text.
//
// Counter-proof: remove kindOffice from candidate and no word matches.
func TestAttachmentTextOfficeEndToEnd(t *testing.T) {
	e := newReindexEnv(t)
	for i, f := range officeFixtures() {
		e.store(withAttachment(fmt.Sprintf("Nachricht %d", i), f.ctype, f.name, f.data))
	}
	ex := attachtext.New(e.log)
	t.Cleanup(func() { _ = ex.Close() })
	x := e.indexer(ex)
	e.work(x, 1)
	for _, f := range officeFixtures() {
		t.Run(f.name, func(t *testing.T) {
			rows, err := e.st.SearchMessages(e.ctx, store.SearchFilter{Scope: storetest.Viewer(t, e.st, e.owner), Query: f.word, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].MatchedAttachment == nil || rows[0].MatchedAttachment.Filename != f.name ||
				!strings.Contains(rows[0].Snippet, store.HighlightStart+f.word+store.HighlightEnd) {
				t.Errorf("%d rows: %+v", len(rows), rows)
			}
		})
	}
	if x.Extracted() != int64(len(officeFixtures())) {
		t.Errorf("extracted %d", x.Extracted())
	}
}

// A damaged Office file is a status, not an error (#127): the message is
// found by its body, its row is failed, and the job is done.
//
// Counter-proof: return Office errors as job errors (an error from
// attachment for a failed Office file) and the job is retried and no row
// exists.
func TestAttachmentTextOfficeDamaged(t *testing.T) {
	e := newReindexEnv(t)
	docx := officetest.DOCX(officetest.P("Kaputtwort"))
	sha := e.store(withAttachment("Defekt", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "Defekt.docx", docx[:len(docx)/2]))
	ex := attachtext.New(e.log)
	t.Cleanup(func() { _ = ex.Close() })
	e.work(e.indexer(ex), 1)
	if n := e.search(store.SearchFilter{Query: "Rueckfrage"}); n != 1 {
		t.Errorf("found %d by the body", n)
	}
	if n := e.count(`SELECT count(*) FROM attachment_texts WHERE message_sha256 = $1 AND status = 'failed' AND filename = 'Defekt.docx'`, sha); n != 1 {
		t.Errorf("%d failed rows", n)
	}
	if state, _, lastErr := e.job(sha); state != store.JobDone {
		t.Errorf("job %s %s", state, lastErr)
	}
}

// A message whose file cannot be read is done without text, so that the
// backfill does not queue it again; and a message that was deleted is
// done without error.
func TestAttachmentTextUnreadableAndGone(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withPDF("weg", "x"))
	e.store(withPDF("lesbar", "y"))
	if err := e.blobs.RemoveIn(storetest.KeyOf(t, e.st, sha).Store, sha); err != nil {
		t.Fatal(err)
	}
	// The job of a message deleted since (its row is gone, so the job has
	// no message reference any more).
	gone := strings.Repeat("e", 64)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: gone, MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	fake := &fakeExtractor{}
	e.work(e.indexer(fake), 1)
	if state, _, _ := e.job(gone); state != store.JobDone {
		t.Errorf("job of a deleted message: %s", state)
	}
	if got := fake.calls(); len(got) != 1 || got[0] != "lesbar" {
		t.Fatalf("extracted %q", got)
	}
	if n := e.count(`SELECT count(*) FROM attachment_index_state WHERE message_sha256 = $1 AND version = $2`, sha, store.AttachmentIndexVersion); n != 1 {
		t.Error("the unreadable message is not done")
	}
	if n := e.count(`SELECT count(*) FROM attachment_texts WHERE message_sha256 = $1`, sha); n != 0 {
		t.Errorf("%d texts of the unreadable message", n)
	}
	n, err := e.st.CountAttachmentPending(e.ctx)
	if err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// The crash-loop guard: a message whose extraction ended the process
// three times (its lease expired each time) fails, and its extractor is
// not called again; jobs retry queues it again.
func TestAttachmentTextCrashLoopGuard(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withPDF("absturz", "x"))
	kinds := []string{store.JobAttachmentText}
	// Three times: the guard of revision 1, now the queue's attempts.
	for i := range 3 {
		claimed, err := e.st.ClaimJobs(e.ctx, kinds, []byte{byte(i + 1)}, time.Minute, 1)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim %d: %v, %v", i, claimed, err)
		}
		// The process died: its lease runs out, and a pool reaps it.
		if _, err := e.conn.Exec(e.ctx, `UPDATE jobs SET lease_until = now() - interval '1 second', run_after = now() WHERE message_sha256 = $1`, sha); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.ReapExpiredJobs(e.ctx, store.JobAttachmentText, store.JobBackoff{First: time.Millisecond, Cap: time.Millisecond}, nil, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := e.conn.Exec(e.ctx, `UPDATE jobs SET run_after = now() WHERE message_sha256 = $1 AND state = 'queued'`, sha); err != nil {
			t.Fatal(err)
		}
	}
	if state, _, code := e.job(sha); state != store.JobFailed || code != jobs.CodeLeaseExpired {
		t.Fatalf("job %s (%s)", state, code)
	}
	fake := &fakeExtractor{}
	e.backfill()
	e.work(e.indexer(fake), 1)
	if got := fake.calls(); len(got) != 0 {
		t.Errorf("extracted again: %q", got)
	}
	if n, err := e.st.RetryFailedJobs(e.ctx, store.JobAttachmentText); err != nil || n != 1 {
		t.Fatalf("retry: %d, %v", n, err)
	}
	e.work(e.indexer(fake), 1)
	if got := fake.calls(); len(got) != 1 {
		t.Errorf("after retry: %q", got)
	}
}

// A shutdown during extraction leaves the message pending, and the job is
// released without counting the attempt, also three times in a row.
func TestAttachmentTextShutdown(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withPDF("shutdown", "x"))
	var started testwait.Signal
	fake := &fakeExtractor{fn: func(ctx context.Context, _ string) ([]attachtext.Result, error) {
		started.Notify()
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	x := e.indexer(fake)
	reg := &jobs.Registry{}
	if err := x.Register(reg); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		ctx, cancel := context.WithCancel(e.ctx)
		woken := started.C()
		done := make(chan error, 1)
		go func() { done <- (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log}).Run(ctx) }()
		select {
		case <-woken:
		case <-time.After(testwait.Limit(t)):
			t.Fatal("not started")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(testwait.Limit(t)):
			t.Fatal("Run did not return")
		}
		var state string
		var attempts int
		if err := e.conn.QueryRow(e.ctx, `SELECT state, attempts FROM jobs WHERE message_sha256 = $1`, sha).Scan(&state, &attempts); err != nil {
			t.Fatal(err)
		}
		if state != store.JobQueued || attempts != 0 {
			t.Fatalf("round %d: %s, %d attempts", i, state, attempts)
		}
	}
	if n := e.count(`SELECT count(*) FROM attachment_index_state`); n != 0 {
		t.Error("marked done at shutdown")
	}
}

// Results of the extraction are statuses, not errors: a message whose
// deadline passed is done with its timeout rows. A PDF module that did not
// compile fails the job at once with its code.
func TestAttachmentTextStatusesAndUnavailable(t *testing.T) {
	e := newReindexEnv(t)
	late := e.store(withPDF("spät", "x"))
	broken := e.store(withPDF("kaputt", "y"))
	busy := e.store(withPDF("wartet", "z"))
	fake := &fakeExtractor{fn: func(_ context.Context, subject string) ([]attachtext.Result, error) {
		switch subject {
		case "kaputt":
			return nil, fmt.Errorf("pdf: %w", attachtext.ErrUnavailable)
		case "wartet":
			return nil, attachtext.ErrBusy
		}
		return []attachtext.Result{{Part: 1, Filename: "a.pdf", Status: attachtext.StatusTimeout}, {Part: 2, Filename: "b.txt", Status: attachtext.StatusTimeout}}, nil
	}}
	e.work(e.indexer(fake), 1)
	if n := e.count(`SELECT count(*) FROM attachment_texts WHERE message_sha256 = $1 AND status = 'timeout' AND body_text IS NULL`, late); n != 2 {
		t.Errorf("%d timeout rows", n)
	}
	if state, _, _ := e.job(late); state != store.JobDone {
		t.Errorf("late: %s", state)
	}
	if state, _, code := e.job(broken); state != store.JobFailed || code != archive.CodeExtractorUnavailable {
		t.Errorf("broken: %s (%s)", state, code)
	}
	// Nothing was read while it waited for another PDF: retried, not done.
	if state, _, code := e.job(busy); state != store.JobQueued || code != archive.CodePDFBusy {
		t.Errorf("busy: %s (%s)", state, code)
	}
	if n := e.count(`SELECT count(*) FROM attachment_index_state WHERE message_sha256 = $1`, busy); n != 0 {
		t.Error("busy message marked done")
	}
	if n, err := e.st.CountFailedJobsWithCode(e.ctx, store.JobAttachmentText, archive.CodeExtractorUnavailable); err != nil || n != 1 {
		t.Errorf("failed with the code: %d, %v", n, err)
	}
}

// The backfill runs to the end over more than one batch with one worker:
// every message gets its state, the queue never holds more than one batch
// of backfill children, and they are extracted newest first. New mail
// stored meanwhile goes before the queued children.
func TestAttachmentBackfillRunsToTheEnd(t *testing.T) {
	e := newReindexEnv(t)
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 2500
	shas := e.seed(withPDF("alt", "x"), total, func(i int) time.Time { return base.Add(-time.Duration(i) * time.Minute) })
	fake := &fakeExtractor{}
	x := e.indexer(fake)
	most, batches := 0, 0
	newStored := false
	archive.SetAttachmentHooks(x, 1000, func(int, bool) {
		batches++
		most = max(most, e.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_text' AND state = 'queued' AND priority = $1`, store.PriorityBackfill))
		if !newStored {
			newStored = true
			e.store(withPDF("neu", "x"))
		}
	}, nil)
	e.backfill()
	e.work(x, 1)
	if n := e.count(`SELECT count(*) FROM attachment_index_state WHERE version = $1`, store.AttachmentIndexVersion); n != total+1 {
		t.Errorf("%d messages done, want %d", n, total+1)
	}
	if most > 1000 || most == 0 {
		t.Errorf("at most %d backfill children queued", most)
	}
	if batches != 3 {
		t.Errorf("%d batches", batches)
	}
	got := fake.calls()
	// The new message was stored after the first batch was queued, and is
	// extracted first.
	if len(got) != total+1 || got[0] != "neu" {
		t.Fatalf("%d calls, first %q", len(got), got[0])
	}
	if n := e.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_backfill' AND state = 'done'`); n != 1 {
		t.Error("the backfill is not done")
	}
	// Newest first: the order of the done children follows sort_at.
	var ordered bool
	if err := e.conn.QueryRow(e.ctx, `SELECT bool_and(ok) FROM (
		SELECT finished_at >= lag(finished_at) OVER (ORDER BY m.sort_at DESC, m.sha256 DESC) IS NOT FALSE AS ok
		FROM jobs j JOIN messages m ON m.sha256 = j.message_sha256 WHERE j.priority = $1 AND m.sha256 = ANY ($2)) x`,
		store.PriorityBackfill, shas).Scan(&ordered); err != nil {
		t.Fatal(err)
	}
	if !ordered {
		t.Error("backfill children did not run newest first")
	}
	// A second run finds nothing.
	e.backfill()
	e.work(x, 1)
	if len(fake.calls()) != total+1 {
		t.Errorf("a second run extracted %d", len(fake.calls())-total-1)
	}
}

// Messages that share one sort_at across a batch boundary are all found:
// the walk orders by (sort_at, sha256) descending like its cursor.
func TestAttachmentBackfillTiesAcrossBatches(t *testing.T) {
	e := newReindexEnv(t)
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	// Rows 996 to 1,005 (index 995 to 1,004) share one sort_at.
	e.seed(withPDF("alt", "x"), 1005, func(i int) time.Time {
		return base.Add(-time.Duration(min(i, 995)) * time.Minute)
	})
	x := e.indexer(&fakeExtractor{})
	e.backfill()
	e.work(x, 1)
	if n := e.count(`SELECT count(*) FROM attachment_index_state`); n != 1005 {
		t.Errorf("%d of 1005 messages done", n)
	}
	if n, err := e.st.CountAttachmentPending(e.ctx); err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
	if n := e.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_backfill' AND state = 'done'`); n != 1 {
		t.Error("the backfill is not done")
	}
}

// The walk goes on across batches whatever the dates of the messages, for
// the texts and for the OCR: every message once, at the first attempt of the
// job, from its payload. Counter-proofs: AttachmentCursor without its own
// MarshalJSON; UnmarshalJSON refuses a missing sort_at; the bounds of a
// position a day narrower.
func TestAttachmentBackfillWithDatesBeyondRange(t *testing.T) {
	at := []time.Time{
		// The first and the last are the ends of what a Date header can give.
		time.Date(10000, 1, 2, 0, 59, 59, 999_999_000, time.UTC), time.Date(10000, 1, 2, 0, 59, 59, 0, time.UTC),
		time.Date(10000, 1, 1, 11, 59, 59, 0, time.UTC), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(0, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(-1, 12, 31, 23, 0, 0, 0, time.UTC), time.Date(-1, 12, 31, 10, 0, 0, 0, time.UTC),
		time.Date(-1, 12, 30, 23, 0, 1, 0, time.UTC), time.Date(-1, 12, 30, 23, 0, 0, 0, time.UTC),
	}
	check := func(t *testing.T, e *reindexEnv, log *bytes.Buffer, kind string, calls, batches int) {
		t.Helper()
		if calls != len(at) || batches != len(at)+1 {
			t.Errorf("%d messages in %d batches", calls, batches)
		}
		if n := e.count(`SELECT count(*) FROM jobs WHERE kind = $1 AND state = 'done' AND last_error IS NULL`, kind); n != 1 {
			t.Errorf("the backfill did not finish at the first attempt")
		}
		if strings.Contains(log.String(), "level=WARN") || strings.Contains(log.String(), "level=ERROR") {
			t.Errorf("log: %s", log)
		}
	}
	env := func(t *testing.T) (*reindexEnv, *bytes.Buffer) {
		log := &bytes.Buffer{}
		e := newReindexEnv(t)
		e.log = slog.New(slog.NewTextHandler(log, nil))
		return e, log
	}
	t.Run("text", func(t *testing.T) {
		e, log := env(t)
		e.seed(withPDF("alt", "x"), len(at), func(i int) time.Time { return at[i] })
		fake := &fakeExtractor{}
		x := e.indexer(fake)
		batches := 0
		archive.SetAttachmentHooks(x, 1, func(int, bool) { batches++ }, nil)
		e.backfill()
		e.work(x, 1)
		check(t, e, log, store.JobAttachmentBackfill, len(fake.calls()), batches)
	})
	t.Run("ocr", func(t *testing.T) {
		e, log := env(t)
		shas := e.seed(withScan("alt", "x"), len(at), func(i int) time.Time { return at[i] })
		for _, sql := range []string{
			`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT 0, s, ` + strconv.Itoa(store.AttachmentIndexVersion) + ` FROM unnest($1::text[]) s`,
			`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status) SELECT 0, s, 1, 'Scan.pdf', 'no_text' FROM unnest($1::text[]) s`,
		} {
			if _, err := e.conn.Exec(e.ctx, sql, shas); err != nil {
				t.Fatal(err)
			}
		}
		fake := &fakeOCR{}
		x := e.ocrIndexer(&fakeExtractor{}, fake)
		batches := 0
		archive.SetAttachmentHooks(x, 1, func(int, bool) { batches++ }, nil)
		if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
			t.Fatal(err)
		}
		e.workOCR(x)
		check(t, e, log, store.JobAttachmentOCRBackfill, len(fake.called()), batches)
	})
}

// Extraction and the backfill write only the two new tables: the xmin of
// every message row is unchanged, those with attachments included.
func TestAttachmentTextLeavesMessagesAlone(t *testing.T) {
	e := newReindexEnv(t)
	e.store(withPDF("eins", "x"))
	e.store("Subject: ohne\r\n\r\nkein Anhang\r\n")
	e.seed(withPDF("alt", "x"), 20, func(i int) time.Time {
		return time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
	})
	before := e.count(`SELECT sum(xmin::text::bigint) FROM messages`)
	e.backfill()
	e.work(e.indexer(&fakeExtractor{}), 2)
	if after := e.count(`SELECT sum(xmin::text::bigint) FROM messages`); after != before {
		t.Error("message rows were written")
	}
	if n := e.count(`SELECT count(*) FROM attachment_index_state`); n != 21 {
		t.Errorf("%d done", n)
	}
}

// asVersion1 gives sha's only copy the state and rows a process at
// version 1 left: part 1 with text, recognised by OCR when ocr is set.
func (e *reindexEnv) asVersion1(sha, filename, text string, ocr bool) {
	e.t.Helper()
	ocrVersion := 0
	if ocr {
		ocrVersion = store.AttachmentOCRVersion
	}
	for _, q := range []string{
		`DELETE FROM attachment_texts WHERE message_sha256 = $1`,
		`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT store_id, sha256, 1 FROM messages WHERE sha256 = $1
			ON CONFLICT (message_sha256, store_id) DO UPDATE SET version = 1`,
	} {
		if _, err := e.conn.Exec(e.ctx, q, sha); err != nil {
			e.t.Fatal(err)
		}
	}
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text, ocr_version)
		SELECT store_id, sha256, 1, $2, 'ok', $3, $4 FROM messages WHERE sha256 = $1`, sha, filename, text, ocrVersion); err != nil {
		e.t.Fatal(err)
	}
}

// TestAttachmentOfficeBackfillKeepsOCR (#127, part 2): copies at version
// 1, one with a scan whose text OCR recognised plus a DOCX, one with only
// a PDF. The v2 backfill and its jobs add the DOCX row, keep the OCR text
// and the PDF's text as they are, and leave both copies at version 2; the
// extractor was asked for Office files only, so no PDF was read. A copy
// at version 1 with a location that does not show its text yet is
// extracted in full (OfficeOnly false), and still only its Office row is
// added. Extracted counts the Office rows inserted.
//
// Counter-proofs: the store ignores the add path (full store for read 1):
// the OCR text is lost; OfficeOnly also with locations needed: the
// variant's options fail.
func TestAttachmentOfficeBackfillKeepsOCR(t *testing.T) {
	e := newReindexEnv(t)
	base := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	scan := e.seed(withPDF("scan", "x"), 1, func(int) time.Time { return base })[0]
	pdf := strings.Repeat("b", 64)
	e.seedAs(pdf, withPDF("pdf", "y"), base.Add(-time.Hour))
	e.asVersion1(scan, "Scan.pdf", "Mahnbescheid erkannt", true)
	e.asVersion1(pdf, "Rechnung.pdf", "Rechnung alt", false)
	fake := &fakeExtractor{fn: func(_ context.Context, subject string) ([]attachtext.Result, error) {
		switch subject {
		case "scan", "needed":
			return []attachtext.Result{
				{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusNoText, PDF: true},
				{Part: 2, Filename: "Angebot.docx", Status: attachtext.StatusOK, Text: "Angebotswort " + subject, Office: true},
			}, nil
		}
		return []attachtext.Result{{Part: 1, Filename: "Rechnung.pdf", Status: attachtext.StatusOK, Text: "Rechnung neu", PDF: true}}, nil
	}}
	x := e.indexer(fake)
	e.backfill()
	e.work(x, 1)
	if status, version, text := e.row(scan, 1); status != "ok" || version != store.AttachmentOCRVersion || text != "Mahnbescheid erkannt" {
		t.Errorf("scan: OCR row %s %d %q", status, version, text)
	}
	if status, _, text := e.row(scan, 2); status != "ok" || text != "Angebotswort scan" {
		t.Errorf("scan: Office row %s %q", status, text)
	}
	if _, _, text := e.row(pdf, 1); text != "Rechnung alt" {
		t.Errorf("pdf: row %q", text)
	}
	if n := e.count(`SELECT count(*) FROM attachment_index_state WHERE message_sha256 = ANY ($1) AND version = $2`, []string{scan, pdf}, store.AttachmentIndexVersion); n != 2 {
		t.Errorf("%d copies at version %d", n, store.AttachmentIndexVersion)
	}
	if got := fake.options(); len(got) != 2 || !got[0].OfficeOnly || !got[1].OfficeOnly {
		t.Errorf("options %+v", got)
	}
	if got := x.Extracted(); got != 1 {
		t.Errorf("extracted %d", got)
	}

	// With a location that does not show the text yet.
	needed := e.store(withPDF("needed", "z"))
	e.asVersion1(needed, "Scan.pdf", "Mahnbescheid zwei", true)
	fake2 := &fakeExtractor{fn: fake.fn}
	e.work(e.indexer(fake2), 1)
	if got := fake2.options(); len(got) != 1 || got[0].OfficeOnly {
		t.Errorf("needed: options %+v", got)
	}
	if _, _, text := e.row(needed, 1); text != "Mahnbescheid zwei" {
		t.Errorf("needed: OCR row %q", text)
	}
	if _, _, text := e.row(needed, 2); text != "Angebotswort needed" {
		t.Errorf("needed: Office row %q", text)
	}
	if n := e.count(`SELECT count(*) FROM message_locations WHERE message_sha256 = $1 AND NOT attachment_text_ok`, needed); n != 0 {
		t.Errorf("needed: %d locations without the text", n)
	}
}

// TestAddCapsMatchExtractor: the store's copies of the extractor's limits
// for adding rows (#127) are equal to them. Counter-proof: change
// store.AttachmentMaxRows to 21: the test fails.
func TestAddCapsMatchExtractor(t *testing.T) {
	if store.AttachmentMaxRows != attachtext.MaxAttachments || store.AttachmentMaxBytes != attachtext.MaxMessageText {
		t.Errorf("store %d rows, %d bytes; extractor %d, %d", store.AttachmentMaxRows, store.AttachmentMaxBytes,
			attachtext.MaxAttachments, attachtext.MaxMessageText)
	}
}
