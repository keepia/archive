package archive_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// OCR of scanned PDF attachments (pklnx/archivum#23, part 2).

// fakeOCR records the subjects and parts it was asked for and answers
// with fn.
type fakeOCR struct {
	mu    sync.Mutex
	calls []ocrCall
	fn    func(ctx context.Context, subject string, parts []int, maxText int) ([]attachtext.Result, error)
}

type ocrCall struct {
	subject string
	parts   []int
	maxText int
}

func (f *fakeOCR) OCR(ctx context.Context, r io.Reader, parts []int, maxText int) ([]attachtext.Result, error) {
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
	f.calls = append(f.calls, ocrCall{subject: subject, parts: append([]int(nil), parts...), maxText: maxText})
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(ctx, subject, parts, maxText)
	}
	out := make([]attachtext.Result, 0, len(parts))
	for _, p := range parts {
		out = append(out, attachtext.Result{Part: p, Filename: "scan.pdf", Status: attachtext.StatusOK, Text: "Erkannt " + subject, PDF: true})
	}
	return out, nil
}

func (f *fakeOCR) called() []ocrCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ocrCall(nil), f.calls...)
}

// withScan is a message with a text body and a scanned PDF (part 1)
// whose page shows text.
func withScan(subject, text string) string {
	return fmt.Sprintf("Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nSiehe Scan.\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"Scan.pdf\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\n%s\r\n--b--\r\n", subject, base64.StdEncoding.EncodeToString(pdftest.Scan(text)))
}

// ocrIndexer is an indexer with OCR on, the extractor x for text and o for
// OCR.
func (e *reindexEnv) ocrIndexer(x archive.AttachmentExtractor, o archive.OCRExtractor) *archive.AttachmentIndexer {
	ix := e.indexer(x)
	ix.OCR, ix.OCRExtractor = true, o
	return ix
}

// workOCR runs the OCR kinds alone, in a pool of one worker, until none is
// due.
func (e *reindexEnv) workOCR(x *archive.AttachmentIndexer) {
	e.t.Helper()
	reg := &jobs.Registry{}
	if err := x.RegisterOCR(reg); err != nil {
		e.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(e.ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			e.t.Fatal(err)
		}
	case <-time.After(testwait.Limit(e.t)):
		e.t.Fatal("the OCR pool did not finish")
	}
}

// ocrJob is the attachment_ocr job of the only copy of sha.
func (e *reindexEnv) ocrJob(sha string) (state string, priority int, lastErr string) {
	e.t.Helper()
	var le *string
	var n int
	if err := e.conn.QueryRow(e.ctx, `SELECT state, priority, last_error, count(*) OVER () FROM jobs WHERE kind = 'attachment_ocr' AND message_sha256 = $1`, sha).
		Scan(&state, &priority, &le, &n); err != nil {
		e.t.Fatalf("OCR job of %s: %v", sha, err)
	}
	if n != 1 {
		e.t.Fatalf("%d OCR jobs for %s", n, sha)
	}
	if le != nil {
		lastErr = *le
	}
	return state, priority, lastErr
}

// row is the status, ocr_version and text of part of sha's only copy.
func (e *reindexEnv) row(sha string, part int) (status string, version int, text string) {
	e.t.Helper()
	var body *string
	if err := e.conn.QueryRow(e.ctx, `SELECT status, ocr_version, body_text FROM attachment_texts WHERE message_sha256 = $1 AND part_index = $2`, sha, part).
		Scan(&status, &version, &body); err != nil {
		e.t.Fatalf("row %s/%d: %v", sha, part, err)
	}
	if body != nil {
		text = *body
	}
	return status, version, text
}

// noTextPDF answers every message with a PDF without text (part 1), as
// the text pass does for a scan.
func noTextPDF() *fakeExtractor {
	return &fakeExtractor{fn: func(context.Context, string) ([]attachtext.Result, error) {
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusNoText, PDF: true}}, nil
	}}
}

// deleteMessage deletes sha's rows, as a retention run does, past its
// guards (session_replication_role, which also skips the cascades: the
// rows that reference the message are deleted here; its jobs stay).
func (e *reindexEnv) deleteMessage(sha string) {
	e.t.Helper()
	for _, q := range []string{
		`SET session_replication_role = replica`,
		`DELETE FROM attachment_texts WHERE message_sha256 = $1`,
		`DELETE FROM attachment_index_state WHERE message_sha256 = $1`,
		`DELETE FROM message_locations WHERE message_sha256 = $1`,
		`DELETE FROM messages WHERE sha256 = $1`,
		`SET session_replication_role = DEFAULT`,
	} {
		var args []any
		if strings.Contains(q, "$1") {
			args = append(args, sha)
		}
		if _, err := e.conn.Exec(e.ctx, q, args...); err != nil {
			e.t.Error(err)
		}
	}
}

// End to end with the real extractor: a stored scan gives no_text and
// queues its OCR job at PriorityOCRNew; the OCR pool recognises it and a
// word only in the scan finds the message. Counter-proof: OCRCandidate
// never set in the text job: no OCR job is queued and the test fails at
// "OCR job".
func TestAttachmentOCREndToEnd(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("Ohne Treffer", "Rechnungsbetrag Kundennummer"))
	ex := attachtext.New(e.log)
	t.Cleanup(func() { _ = ex.Close() })
	x := e.ocrIndexer(ex, ex)
	e.work(x, 1)
	if status, version, _ := e.row(sha, 1); status != "no_text" || version != 0 {
		t.Fatalf("after the text pass: %s, version %d", status, version)
	}
	if state, prio, _ := e.ocrJob(sha); state != store.JobQueued || prio != store.PriorityOCRNew {
		t.Fatalf("OCR job %s, priority %d", state, prio)
	}
	if n := e.search(store.SearchFilter{Query: "Rechnungsbetrag"}); n != 0 {
		t.Fatalf("found before OCR: %d", n)
	}
	e.workOCR(x)
	status, version, text := e.row(sha, 1)
	if status != "ok" || version != store.AttachmentOCRVersion || !strings.Contains(text, "Rechnungsbetrag") {
		t.Fatalf("after OCR: %s, version %d, %q", status, version, text)
	}
	if n := e.search(store.SearchFilter{Query: "Rechnungsbetrag"}); n != 1 {
		t.Errorf("found %d by the scan's text", n)
	}
	if state, _, _ := e.ocrJob(sha); state != store.JobDone {
		t.Errorf("OCR job %s", state)
	}
	if x.Recognized() != 1 {
		t.Errorf("recognized %d", x.Recognized())
	}
	if n, err := e.st.CountAttachmentOCRPending(e.ctx); err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// With OCR off, the text job stores the same rows but queues no OCR.
// Counter-proof: OCRCandidate without x.OCR: the job is queued and the
// test fails.
func TestAttachmentOCROffQueuesNothing(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("aus", "x"))
	e.work(e.indexer(noTextPDF()), 1)
	if n := e.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_ocr'`); n != 0 {
		t.Errorf("%d OCR jobs with OCR off", n)
	}
	if status, version, _ := e.row(sha, 1); status != "no_text" || version != 0 {
		t.Errorf("row %s, version %d", status, version)
	}
	if n, err := e.st.CountAttachmentOCRPending(e.ctx); err != nil || n != 1 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// A copy from before the migration (finding 3 of the plan review): a
// non-PDF row without text and a scan, both at ocr_version 0. One OCR job
// marks both tried, and the next backfill queues nothing for the copy.
// Counter-proof: mark only the parts with a Result (SaveAttachmentOCR
// with the parts of the Results): the text row stays at 0, the backfill
// queues the copy again and the test fails at "backfill".
func TestAttachmentOCRMarksNonPDFPartsTried(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("alt", "x"))
	k := storetest.KeyOf(t, e.st, sha)
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_index_state (store_id, message_sha256, version) VALUES ($1, $2, $3);
		`, k.Store, sha, store.AttachmentIndexVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status)
		VALUES ($1, $2, 0, 'leer.txt', 'no_text'), ($1, $2, 1, 'Scan.pdf', 'no_text')`, k.Store, sha); err != nil {
		t.Fatal(err)
	}
	if _, err := e.conn.Exec(e.ctx, `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	fake := &fakeOCR{fn: func(_ context.Context, _ string, parts []int, _ int) ([]attachtext.Result, error) {
		// The text part is not a PDF: no Result for it.
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusNoText, PDF: true}}, nil
	}}
	x := e.ocrIndexer(&fakeExtractor{}, fake)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	if got := fake.called(); len(got) != 1 || fmt.Sprint(got[0].parts) != "[0 1]" {
		t.Fatalf("OCR calls %+v", got)
	}
	for _, part := range []int{0, 1} {
		if status, version, _ := e.row(sha, part); status != "no_text" || version != store.AttachmentOCRVersion {
			t.Errorf("part %d: %s, version %d", part, status, version)
		}
	}
	if _, err := e.conn.Exec(e.ctx, `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	if n := e.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_ocr'`); n != 0 || len(fake.called()) != 1 {
		t.Errorf("backfill: %d OCR jobs, %d calls", n, len(fake.called()))
	}
}

// Results of OCR are statuses, not errors: a timeout, a failure or no
// text keep the row no_text and mark it tried; the job is done.
// Counter-proof: MarkAttachmentOCRTried given no parts: the rows stay at
// 0 and the test fails.
func TestAttachmentOCRStatuses(t *testing.T) {
	e := newReindexEnv(t)
	shas := map[attachtext.Status]string{}
	for _, s := range []attachtext.Status{attachtext.StatusTimeout, attachtext.StatusFailed, attachtext.StatusNoText} {
		shas[s] = e.store(withScan(string(s), "x"))
	}
	none := e.store(withScan("keins", "x"))
	x := e.ocrIndexer(noTextPDF(), &fakeOCR{fn: func(_ context.Context, subject string, _ []int, _ int) ([]attachtext.Result, error) {
		if subject == "keins" {
			return nil, nil // not reached in the message's limits
		}
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.Status(subject), PDF: true}}, nil
	}})
	e.work(x, 1)
	e.workOCR(x)
	for _, sha := range append([]string{none}, shas[attachtext.StatusTimeout], shas[attachtext.StatusFailed], shas[attachtext.StatusNoText]) {
		if status, version, text := e.row(sha, 1); status != "no_text" || version != store.AttachmentOCRVersion || text != "" {
			t.Errorf("%s: %s, version %d, %q", sha, status, version, text)
		}
		if state, _, _ := e.ocrJob(sha); state != store.JobDone {
			t.Errorf("%s: job %s", sha, state)
		}
	}
	if n, err := e.st.CountAttachmentOCRPending(e.ctx); err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// An OCR module (or the PDF module that renders) that did not compile
// fails the job at once with its code; a turn not given in time is
// retried. Counter-proof: ErrOCRUnavailable returned as a plain error
// (retried): the job is queued again, not failed, and the test fails.
func TestAttachmentOCRUnavailable(t *testing.T) {
	e := newReindexEnv(t)
	ocrBroken := e.store(withScan("ocr", "x"))
	pdfBroken := e.store(withScan("pdf", "y"))
	busy := e.store(withScan("wartet", "z"))
	x := e.ocrIndexer(noTextPDF(), &fakeOCR{fn: func(_ context.Context, subject string, _ []int, _ int) ([]attachtext.Result, error) {
		switch subject {
		case "ocr":
			return nil, fmt.Errorf("x: %w", attachtext.ErrOCRUnavailable)
		case "pdf":
			return nil, fmt.Errorf("x: %w", attachtext.ErrUnavailable)
		}
		return nil, attachtext.ErrBusy
	}})
	e.work(x, 1)
	e.workOCR(x)
	for _, sha := range []string{ocrBroken, pdfBroken} {
		if state, _, code := e.ocrJob(sha); state != store.JobFailed || code != archive.CodeOCRUnavailable {
			t.Errorf("%s: %s (%s)", sha, state, code)
		}
	}
	if state, _, code := e.ocrJob(busy); state != store.JobQueued || code != archive.CodePDFBusy {
		t.Errorf("busy: %s (%s)", state, code)
	}
	for _, sha := range []string{ocrBroken, pdfBroken, busy} {
		if _, version, _ := e.row(sha, 1); version != 0 {
			t.Errorf("%s marked tried", sha)
		}
	}
	if n, err := e.st.CountFailedJobsWithCode(e.ctx, store.JobAttachmentOCR, archive.CodeOCRUnavailable); err != nil || n != 2 {
		t.Errorf("failed with the code: %d, %v", n, err)
	}
	// The failed ones wait for jobs retry and are not counted as pending.
	if n, err := e.st.CountAttachmentOCRPending(e.ctx); err != nil || n != 1 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// The crash-loop guard: a copy whose OCR ended the process three times
// fails, and is not recognised again until jobs retry. Counter-proof:
// AttachmentOCRMaxAttempts 5: the third reap queues it again and the test
// fails at "job".
func TestAttachmentOCRCrashLoopGuard(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("absturz", "x"))
	x := e.ocrIndexer(noTextPDF(), &fakeOCR{})
	e.work(x, 1)
	kinds := []string{store.JobAttachmentOCR}
	for i := range 3 {
		claimed, err := e.st.ClaimJobs(e.ctx, kinds, []byte{byte(i + 1)}, time.Minute, 1)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim %d: %v, %v", i, claimed, err)
		}
		if _, err := e.conn.Exec(e.ctx, `UPDATE jobs SET lease_until = now() - interval '1 second', run_after = now() WHERE kind = 'attachment_ocr'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.ReapExpiredJobs(e.ctx, store.JobAttachmentOCR, store.JobBackoff{First: time.Millisecond, Cap: time.Millisecond}, nil, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := e.conn.Exec(e.ctx, `UPDATE jobs SET run_after = now() WHERE kind = 'attachment_ocr' AND state = 'queued'`); err != nil {
			t.Fatal(err)
		}
	}
	if state, _, code := e.ocrJob(sha); state != store.JobFailed || code != jobs.CodeLeaseExpired {
		t.Fatalf("job %s (%s)", state, code)
	}
	fake := &fakeOCR{}
	x.OCRExtractor = fake
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	if got := fake.called(); len(got) != 0 {
		t.Errorf("recognised again: %+v", got)
	}
	if n, err := e.st.RetryFailedJobs(e.ctx, store.JobAttachmentOCR); err != nil || n != 1 {
		t.Fatalf("retry: %d, %v", n, err)
	}
	e.workOCR(x)
	if got := fake.called(); len(got) != 1 {
		t.Errorf("after retry: %+v", got)
	}
}

// A shutdown during OCR releases the job without counting the attempt and
// stores nothing. Counter-proof: the handler swallows the OCR error
// (stores the empty result and returns nil): the job is done and the row
// marked tried, and the test fails.
func TestAttachmentOCRShutdown(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("shutdown", "x"))
	var started testwait.Signal
	x := e.ocrIndexer(noTextPDF(), &fakeOCR{fn: func(ctx context.Context, _ string, _ []int, _ int) ([]attachtext.Result, error) {
		started.Notify()
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	e.work(x, 1)
	reg := &jobs.Registry{}
	if err := x.RegisterOCR(reg); err != nil {
		t.Fatal(err)
	}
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
	if err := e.conn.QueryRow(e.ctx, `SELECT state, attempts FROM jobs WHERE kind = 'attachment_ocr' AND message_sha256 = $1`, sha).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != store.JobQueued || attempts != 0 {
		t.Errorf("job %s, %d attempts", state, attempts)
	}
	if _, version, _ := e.row(sha, 1); version != 0 {
		t.Error("marked tried at shutdown")
	}
}

// A message deleted after its OCR job was queued: done, nothing written,
// also when the message goes while OCR runs. Counter-proof: SaveAttachmentOCR
// treating a missing row as an error (LockMessageForText's no rows
// returned): the job is retried and the test fails at "deleted while".
func TestAttachmentOCRGone(t *testing.T) {
	e := newReindexEnv(t)
	before := e.store(withScan("vorher", "x"))
	during := e.store(withScan("während", "y"))
	x := e.ocrIndexer(noTextPDF(), &fakeOCR{fn: func(_ context.Context, subject string, _ []int, _ int) ([]attachtext.Result, error) {
		if subject == "während" {
			e.deleteMessage(during)
		}
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusOK, Text: "Text", PDF: true}}, nil
	}})
	e.work(x, 1)
	keyBefore := storetest.KeyOf(t, e.st, before)
	e.deleteMessage(before)
	e.workOCR(x)
	var state string
	if err := e.conn.QueryRow(e.ctx, `SELECT state FROM jobs WHERE kind = 'attachment_ocr' AND key = $1`, store.MessageJobKey(keyBefore)).Scan(&state); err != nil || state != store.JobDone {
		t.Errorf("deleted before: %s, %v", state, err)
	}
	if n := e.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_ocr' AND state <> 'done'`); n != 0 {
		t.Errorf("deleted while: %d jobs not done", n)
	}
	if n := e.count(`SELECT count(*) FROM attachment_texts`); n != 0 {
		t.Errorf("%d texts of deleted messages", n)
	}
}

// The text budget (decision 14): OCR text only up to what the message has
// left of MaxMessageText. Counter-proof: the budget ignored (maxText
// MaxMessageText): the call gets 1 MiB and the test fails.
func TestAttachmentOCRTextBudget(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("voll", "x"))
	x := e.ocrIndexer(noTextPDF(), nil)
	e.work(x, 1)
	k := storetest.KeyOf(t, e.st, sha)
	const left = 10 << 10
	used := attachtext.MaxMessageText - left
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text, ocr_version)
		VALUES ($1, $2, 7, 'a.txt', 'ok', repeat('a', $3), 0)`, k.Store, sha, used); err != nil {
		t.Fatal(err)
	}
	fake := &fakeOCR{}
	x.OCRExtractor = fake
	e.workOCR(x)
	if got := fake.called(); len(got) != 1 || got[0].maxText != left {
		t.Fatalf("OCR calls %+v, want maxText %d", got, left)
	}
	// At the limit, nothing is recognised and the part is marked tried.
	full := e.store(withScan("ganz voll", "y"))
	e.work(x, 1)
	kf := storetest.KeyOf(t, e.st, full)
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text, ocr_version)
		VALUES ($1, $2, 7, 'a.txt', 'ok', repeat('a', $3), 0)`, kf.Store, full, attachtext.MaxMessageText); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	if got := fake.called(); len(got) != 1 {
		t.Errorf("OCR at the limit: %+v", got)
	}
	if status, version, _ := e.row(full, 1); status != "no_text" || version != store.AttachmentOCRVersion {
		t.Errorf("at the limit: %s, version %d", status, version)
	}
}

// A message that cannot be read to its end (pklnx/archivum#163): what OCR
// recognised before the break is stored and marked tried, the parts after
// it stay pending, and the job fails with its code, so that `jobs retry
// attachment_ocr` tries again. Counter-proof: every pending part marked
// tried on ErrMessageRead (w.Parts kept): part 2 leaves the backlog and
// the test fails at "part 2".
func TestAttachmentOCRMessageUnreadable(t *testing.T) {
	e := newReindexEnv(t)
	raw := fmt.Sprintf("Subject: abgebrochen\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"a.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n%[1]s\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"b.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n%[1]s\r\n--b--\r\n",
		base64.StdEncoding.EncodeToString(pdftest.Scan("x")))
	sha := e.store(raw)
	x := e.ocrIndexer(&fakeExtractor{fn: func(context.Context, string) ([]attachtext.Result, error) {
		return []attachtext.Result{
			{Part: 0, Filename: "a.pdf", Status: attachtext.StatusNoText, PDF: true},
			{Part: 1, Filename: "b.pdf", Status: attachtext.StatusNoText, PDF: true},
		}, nil
	}}, &fakeOCR{fn: func(context.Context, string, []int, int) ([]attachtext.Result, error) {
		return []attachtext.Result{{Part: 0, Filename: "a.pdf", Status: attachtext.StatusOK, Text: "Vorher erkannt", PDF: true}},
			&attachtext.MessageReadError{Last: 1, Err: errors.New("multipart: NextPart: disk read error")}
	}})
	e.work(x, 1)
	e.workOCR(x)
	if status, version, text := e.row(sha, 0); status != "ok" || version != store.AttachmentOCRVersion || text != "Vorher erkannt" {
		t.Errorf("part 1: %s, version %d, %q", status, version, text)
	}
	if status, version, _ := e.row(sha, 1); status != "no_text" || version != 0 {
		t.Errorf("part 2: %s, version %d", status, version)
	}
	if state, _, code := e.ocrJob(sha); state != store.JobFailed || code != archive.CodeMessageUnreadable {
		t.Errorf("job %s (%s)", state, code)
	}
}

// The OCR backfill runs to the end over more than one batch, newest
// first, and skips a copy whose OCR job failed; a second run finds
// nothing. Counter-proof: the batch size of the indexer ignored (always
// store.AttachmentBackfillBatch): one batch, and the test fails.
func TestAttachmentOCRBackfillRunsToTheEnd(t *testing.T) {
	e := newReindexEnv(t)
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = 25
	shas := e.seed(withScan("alt", "x"), total, func(i int) time.Time { return base.Add(-time.Duration(i) * time.Minute) })
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT 0, s, $2 FROM unnest($1::text[]) s;
		`, shas, store.AttachmentIndexVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := e.conn.Exec(e.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status)
		SELECT 0, s, 1, 'Scan.pdf', 'no_text' FROM unnest($1::text[]) s`, shas); err != nil {
		t.Fatal(err)
	}
	// The newest copy failed before: skipped until jobs retry.
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentOCR, Key: store.MessageJobKey(store.MessageKey{SHA256: shas[0]}),
		MessageSHA256: shas[0], MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.conn.Exec(e.ctx, `UPDATE jobs SET state = 'failed' WHERE message_sha256 = $1`, shas[0]); err != nil {
		t.Fatal(err)
	}
	fake := &fakeOCR{}
	x := e.ocrIndexer(&fakeExtractor{}, fake)
	batches := 0
	archive.SetAttachmentHooks(x, 10, func(int, bool) { batches++ }, nil)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	got := fake.called()
	if len(got) != total-1 || batches != 3 {
		t.Fatalf("%d calls, %d batches", len(got), batches)
	}
	if n := e.count(`SELECT count(*) FROM attachment_texts WHERE ocr_version = $1 AND status = 'ok'`, store.AttachmentOCRVersion); n != total-1 {
		t.Errorf("%d recognised", n)
	}
	if _, version, _ := e.row(shas[0], 1); version != 0 {
		t.Error("the failed copy was recognised")
	}
	var ordered bool
	if err := e.conn.QueryRow(e.ctx, `SELECT bool_and(ok) FROM (
		SELECT finished_at >= lag(finished_at) OVER (ORDER BY m.sort_at DESC, m.sha256 DESC) IS NOT FALSE AS ok
		FROM jobs j JOIN messages m ON m.sha256 = j.message_sha256 WHERE j.kind = 'attachment_ocr' AND j.state = 'done') x`).Scan(&ordered); err != nil {
		t.Fatal(err)
	}
	if !ordered {
		t.Error("OCR backfill children did not run newest first")
	}
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	if len(fake.called()) != total-1 {
		t.Errorf("a second run recognised %d", len(fake.called())-total+1)
	}
}

// A message cut off after its pending parts (review of pklnx/archivum#192:
// the last part ends without its boundary, and text extraction stored it
// as failed): what OCR recognised is stored, every pending part is marked
// tried and the job is done, not failed. Counter-proof: fail on every
// ErrMessageRead (readErr set whatever was reached): the job fails with
// "message file unreadable" and the test fails.
func TestAttachmentOCRMessageCutAfterPending(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("abgeschnitten", "x"))
	x := e.ocrIndexer(&fakeExtractor{fn: func(context.Context, string) ([]attachtext.Result, error) {
		return []attachtext.Result{
			{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusNoText, PDF: true},
			{Part: 2, Filename: "rest.pdf", Status: attachtext.StatusFailed, PDF: true},
		}, nil
	}}, &fakeOCR{fn: func(context.Context, string, []int, int) ([]attachtext.Result, error) {
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusOK, Text: "Erkannt", PDF: true}},
			&attachtext.MessageReadError{Last: 2, Err: errors.New("multipart: unexpected EOF")}
	}})
	e.work(x, 1)
	e.workOCR(x)
	if status, version, text := e.row(sha, 1); status != "ok" || version != store.AttachmentOCRVersion || text != "Erkannt" {
		t.Errorf("scan: %s, version %d, %q", status, version, text)
	}
	if state, _, code := e.ocrJob(sha); state != store.JobDone {
		t.Errorf("job %s (%s)", state, code)
	}
	if n, err := e.st.CountAttachmentOCRPending(e.ctx); err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// A message whose file cannot be opened (a restore in progress, a
// storage fault) fails its OCR job with its code and marks nothing tried;
// once the file is back, `jobs retry attachment_ocr` recognises the scan.
// Counter-proof: mark the parts tried and finish on the open error (the
// old behaviour): the job is done and the test fails at "missing file".
func TestAttachmentOCRMessageFileMissing(t *testing.T) {
	e := newReindexEnv(t)
	sha := e.store(withScan("fehlt", "x"))
	ocr := &fakeOCR{fn: func(context.Context, string, []int, int) ([]attachtext.Result, error) {
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusOK, Text: "Wieder da", PDF: true}}, nil
	}}
	x := e.ocrIndexer(&fakeExtractor{fn: func(context.Context, string) ([]attachtext.Result, error) {
		return []attachtext.Result{{Part: 1, Filename: "Scan.pdf", Status: attachtext.StatusNoText, PDF: true}}, nil
	}}, ocr)
	e.work(x, 1)
	var file string
	if err := filepath.WalkDir(e.blobs.Root(), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(d.Name(), sha) {
			file = p
		}
		return err
	}); err != nil || file == "" {
		t.Fatalf("message file: %q %v", file, err)
	}
	aside := filepath.Join(t.TempDir(), "aside")
	if err := os.Rename(file, aside); err != nil {
		t.Fatal(err)
	}
	e.workOCR(x)
	if state, _, code := e.ocrJob(sha); state != store.JobFailed || code != archive.CodeMessageUnreadable {
		t.Fatalf("missing file: job %s (%s)", state, code)
	}
	if status, version, _ := e.row(sha, 1); status != "no_text" || version != 0 {
		t.Errorf("missing file: %s, version %d", status, version)
	}
	if n := len(ocr.called()); n != 0 {
		t.Errorf("OCR called %d times without the file", n)
	}
	if err := os.Rename(aside, file); err != nil {
		t.Fatal(err)
	}
	if n, err := e.st.RetryFailedJobs(e.ctx, store.JobAttachmentOCR); err != nil || n != 1 {
		t.Fatalf("retry: %d, %v", n, err)
	}
	e.workOCR(x)
	if status, version, text := e.row(sha, 1); status != "ok" || version != store.AttachmentOCRVersion || text != "Wieder da" {
		t.Errorf("after the retry: %s, version %d, %q", status, version, text)
	}
}
