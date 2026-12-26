package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// blockingKind registers a test kind whose handler signals that it runs
// and then waits for the end of its context.
func blockingKind(t *testing.T) *testwait.Signal {
	t.Helper()
	var started testwait.Signal
	testJobKinds = []jobs.Kind{{Name: "test", Handler: func(ctx context.Context, _ jobs.Job) error {
		started.Notify()
		<-ctx.Done()
		return ctx.Err()
	}}}
	t.Cleanup(func() { testJobKinds = nil })
	return &started
}

func jobsEnv(t *testing.T) (*store.Store, *pgx.Conn) {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	// A test instance: the worker starts it without encryption at setup.
	t.Setenv(config.EnvEncryptionAtSetup, "off")
	// The modules are not compiled at the start of a pool in these tests.
	stubWarm(t)
	return st, conn
}

// stubWarm replaces the compile of both modules at the start of the pools
// and returns the number of calls.
func stubWarm(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := warmModules
	warmModules = func(context.Context, *attachtext.Extractor, *slog.Logger) { n.Add(1) }
	t.Cleanup(func() { warmModules = old })
	return &n
}

func jobState(t *testing.T, conn *pgx.Conn, key string) (state string, attempts int, leased bool) {
	t.Helper()
	return jobStateOf(t, conn, "test", key)
}

func jobStateOf(t *testing.T, conn *pgx.Conn, kind, key string) (state string, attempts int, leased bool) {
	t.Helper()
	if err := conn.QueryRow(context.Background(), `SELECT state, attempts, lease_token IS NOT NULL FROM jobs WHERE kind = $1 AND key = $2`, kind, key).
		Scan(&state, &attempts, &leased); err != nil {
		t.Fatal(err)
	}
	return state, attempts, leased
}

func lastError(t *testing.T, conn *pgx.Conn, kind, key string) string {
	t.Helper()
	var e *string
	if err := conn.QueryRow(context.Background(), `SELECT last_error FROM jobs WHERE kind = $1 AND key = $2`, kind, key).Scan(&e); err != nil {
		t.Fatal(err)
	}
	if e == nil {
		return ""
	}
	return *e
}

// TestWorkerCommand: worker refuses 0 workers; it runs a job, and after
// its context ends it returns without an error and the job is queued
// again without the attempt. With OCR on (the default) it compiles both
// modules once before its pools run. Counter-proof: runPools without
// warmModules: 0 compiles and the test fails.
func TestWorkerCommand(t *testing.T) {
	st, conn := jobsEnv(t)
	t.Setenv(config.EnvJobWorkers, "0")
	if err := runCmd(t, newWorkerCmd(), ""); err == nil || !strings.Contains(err.Error(), config.EnvJobWorkers+"=0") {
		t.Fatalf("worker with 0: %v", err)
	}
	t.Setenv(config.EnvJobWorkers, "1")
	warmed := stubWarm(t)
	started := blockingKind(t)
	if _, err := st.EnqueueJobs(context.Background(), []store.NewJob{{Kind: "test", Key: "a", MaxAttempts: 1}}, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := newWorkerCmd()
	cmd.SetArgs(nil)
	done := make(chan error, 1)
	woken := started.C()
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case <-woken:
	case err := <-done:
		t.Fatalf("worker ended before the job ran: %v", err)
	case <-time.After(testwait.Limit(t)):
		t.Fatal("the job did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker after the cancel: %v", err)
		}
	case <-time.After(testwait.Limit(t)):
		t.Fatal("worker did not stop")
	}
	if state, attempts, leased := jobState(t, conn, "a"); state != store.JobQueued || attempts != 0 || leased {
		t.Errorf("job after the worker stopped: %s, %d attempts, leased %v", state, attempts, leased)
	}
	// OCR is on by default: the worker compiled both modules once, before
	// its pools claimed (the job ran after it).
	if n := warmed.Load(); n != 1 {
		t.Errorf("modules compiled %d times", n)
	}
}

// TestWorkerCommandReapsOCRWithOCROff: the worker with OCR off hands back
// an OCR job whose process died once its lease has expired, without
// running it (pklnx/archivum#193). Counter-proof: newWorkerCmd builds its
// own plain pool instead of mainPool: the job stays running and the test
// fails.
func TestWorkerCommandReapsOCRWithOCROff(t *testing.T) {
	st, conn := jobsEnv(t)
	t.Setenv(config.EnvJobWorkers, "1")
	t.Setenv(config.EnvOCR, "off")
	started := blockingKind(t)
	var ocrRan atomic.Int32
	testOCRKinds = []jobs.Kind{{Name: "test_ocr", Handler: func(context.Context, jobs.Job) error { ocrRan.Add(1); return nil }}}
	t.Cleanup(func() { testOCRKinds = nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{{Kind: "test", Key: "a", MaxAttempts: 1}, {Kind: "test_ocr", Key: "dead", MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE jobs SET state = 'running', attempts = 1, lease_token = '\x02', lease_until = now() - interval '1 second'
		WHERE kind = 'test_ocr' AND key = 'dead'`); err != nil {
		t.Fatal(err)
	}
	cmd := newWorkerCmd()
	cmd.SetArgs(nil)
	done := make(chan error, 1)
	woken := started.C()
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case <-woken:
	case err := <-done:
		t.Fatalf("worker ended before the job ran: %v", err)
	case <-time.After(testwait.Limit(t)):
		t.Fatal("the job did not start")
	}
	// The main pool reaps before it claims in a pass.
	if state, attempts, leased := jobStateOf(t, conn, "test_ocr", "dead"); state != store.JobQueued || attempts != 1 || leased {
		t.Errorf("expired OCR job: %s, %d attempts, leased %v", state, attempts, leased)
	}
	if e := lastError(t, conn, "test_ocr", "dead"); e != jobs.CodeLeaseExpired {
		t.Errorf("expired OCR job: last_error %q", e)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker after the cancel: %v", err)
		}
	case <-time.After(testwait.Limit(t)):
		t.Fatal("worker did not stop")
	}
	if n := ocrRan.Load(); n != 0 {
		t.Errorf("OCR handler ran %d times with OCR off", n)
	}
}

// TestMainPool: the main pool reaps the OCR kinds (ReapOnly) only with
// OCR off; it claims the kinds it is given either way. Counter-proofs:
// ReapOnly set also with OCR on: the On case fails; ReapOnly built from
// x.OCRKinds() alone: test_ocr is missing and the Off case fails.
func TestMainPool(t *testing.T) {
	testOCRKinds = []jobs.Kind{{Name: "test_ocr", Handler: func(context.Context, jobs.Job) error { return nil }}}
	t.Cleanup(func() { testOCRKinds = nil })
	kinds := &jobs.Registry{}
	if err := kinds.Register(jobs.Kind{Name: "test", Handler: func(context.Context, jobs.Job) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	x := &archive.AttachmentIndexer{}
	for _, ocr := range []bool{true, false} {
		p, err := mainPool(&app{cfg: &config.Config{JobWorkers: 2, OCR: ocr}}, kinds, x, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		if p.Kinds != kinds || p.Workers != 2 {
			t.Errorf("OCR %v: kinds %v, workers %d", ocr, p.Kinds.Names(), p.Workers)
		}
		got := strings.Join(p.ReapOnly.Names(), ",")
		if want := map[bool]string{true: "", false: "test_ocr,attachment_ocr,attachment_ocr_backfill"}[ocr]; got != want {
			t.Errorf("OCR %v: reap-only %q, want %q", ocr, got, want)
		}
		if ocr && p.ReapOnly != nil {
			t.Error("OCR on: ReapOnly set")
		}
	}
}

// TestStartJobs: serve's pool is off with 0 workers and says so; with 1,
// it runs jobs and its stop releases a running one.
func TestStartJobs(t *testing.T) {
	st, conn := jobsEnv(t)
	started := blockingKind(t)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := &config.Config{JobWorkers: 0}
	stop, err := startJobs(context.Background(), &app{cfg: cfg, store: st}, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if !strings.Contains(logs.String(), "jobs off in this process") || !strings.Contains(logs.String(), "archivum worker") {
		t.Errorf("log with 0 workers: %s", logs.String())
	}
	if _, err := st.EnqueueJobs(context.Background(), []store.NewJob{{Kind: "test", Key: "a", MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := jobState(t, conn, "a"); state != store.JobQueued {
		t.Fatalf("ran with 0 workers: %s", state)
	}

	logs.Reset()
	cfg.JobWorkers = 1
	woken := started.C()
	stop, err = startJobs(context.Background(), &app{cfg: cfg, store: st}, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-woken:
	case <-time.After(testwait.Limit(t)):
		stop()
		t.Fatal("the job did not start")
	}
	stop()
	if !strings.Contains(logs.String(), `msg="jobs on" workers=1 kinds=test,attachment_text,attachment_backfill,storage_fold,usage_refresh`) {
		t.Errorf("log with 1 worker: %s", logs.String())
	}
	if state, attempts, leased := jobState(t, conn, "a"); state != store.JobQueued || attempts != 0 || leased {
		t.Errorf("job after stop: %s, %d attempts, leased %v", state, attempts, leased)
	}
}

// TestJobsRetryCommand: failed jobs of the kind are queued again, with
// an audit entry; the status line shows the queue.
func TestJobsRetryCommand(t *testing.T) {
	st, conn := jobsEnv(t)
	t.Setenv(config.EnvOperator, "alice")
	ctx := context.Background()
	status := func() string {
		t.Helper()
		out := captureStdout(t, func() {
			if err := runCmd(t, newStatusCmd(), ""); err != nil {
				t.Error(err)
			}
		})
		// The jobs line; the encryption at rest line follows it (#392,
		// part 3).
		for line := range strings.SplitSeq(out, "\n") {
			if strings.HasPrefix(line, "jobs: ") {
				return line
			}
		}
		t.Fatalf("status without a jobs line:\n%s", out)
		return ""
	}
	if line := status(); line != "jobs: none" {
		t.Errorf("status without jobs: %q", line)
	}
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{{Kind: "test", Key: "a", MaxAttempts: 1}, {Kind: "test", Key: "b", MaxAttempts: 1}}, false); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `UPDATE jobs SET state = 'failed', attempts = 1, last_error = 'panic', finished_at = now() WHERE key = 'a' RETURNING 1`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	if line := status(); !strings.HasPrefix(line, "jobs: test 1 queued (oldest ") || !strings.HasSuffix(line, "), 1 failed") {
		t.Errorf("status: %q", line)
	}

	if out, err := runOut(t, newJobsCmd(), "retry", "Bad-Kind"); err == nil {
		t.Errorf("invalid kind: %s", out)
	}
	out, err := runOut(t, newJobsCmd(), "retry", "test")
	if err != nil || !strings.Contains(out, "queued 1 failed test job(s) again") {
		t.Fatalf("retry: %v\n%s", err, out)
	}
	if state, attempts, _ := jobState(t, conn, "a"); state != store.JobQueued || attempts != 0 {
		t.Errorf("after retry: %s %d", state, attempts)
	}
	var details string
	if err := conn.QueryRow(ctx, `SELECT details::text FROM audit_log WHERE action = 'jobs.retry' AND actor = 'cli'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"kind": "test"`, `"jobs": 1`, `"operator": "alice"`} {
		if !strings.Contains(details, want) {
			t.Errorf("audit details %s, want %s", details, want)
		}
	}
}

func TestFormatJobsStatus(t *testing.T) {
	got := formatJobsStatus([]store.JobStat{
		{Kind: "attachment_text", Queued: 1234, OldestDue: 3*time.Minute + 20*time.Second, Running: 1, Failed: 2},
		{Kind: "attachment_backfill", Queued: 1},
		{Kind: "ocr", Retrying: 2, OldestDue: 50 * time.Hour},
	})
	want := "jobs: attachment_text 1234 queued (oldest 3m), 1 running, 2 failed; attachment_backfill 1 queued; ocr 0 queued (oldest 2d), 2 retrying"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got := formatJobsStatus(nil); got != "jobs: none" {
		t.Errorf("empty: %q", got)
	}
}

// TestReindexAttachments: reindex extracts the attachment text of every
// pending message in the foreground, more than one backfill batch, and
// says how many jobs it left to another process. With
// ARCHIVUM_JOB_WORKERS=0 (a web server that runs no jobs) it still
// runs one.
func TestReindexAttachments(t *testing.T) {
	st, conn := jobsEnv(t)
	t.Setenv(config.EnvJobWorkers, "0")
	ctx := context.Background()
	blobs, err := blobstore.New(os.Getenv(config.EnvDataDir))
	if err != nil {
		t.Fatal(err)
	}
	raw := "Subject: alt\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--b\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=\"liste.csv\"\r\n\r\nArtikel;Preis\r\n--b--\r\n"
	blob, _, err := blobs.Put(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	const total = 2500
	// Readers open a message by its hash: every seeded row gets a hard
	// link to the one file.
	for i := 1; i <= total+1; i++ {
		dst := filepath.Join(blobs.Root(), filepath.FromSlash(blobstore.RelPath(fmt.Sprintf("%064x", i))))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(blobs.Root(), filepath.FromSlash(blob.Path)), dst); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec(ctx, `INSERT INTO messages (sha256, size, stored_path, sent_at, has_attachment, index_version)
		SELECT lpad(to_hex(i), 64, '0'), 100, $1, timestamptz '2020-01-01' - i * interval '1 minute', true, $2
		FROM generate_series(1, $3::int + 1) i`, blobstore.RelPath(blob.SHA256), store.IndexVersion, total); err != nil {
		t.Fatal(err)
	}
	// The last message is being extracted by another process.
	held := fmt.Sprintf("%064x", total+1)
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: held, MessageSHA256: held, MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE jobs SET state = 'running', lease_token = '\x01', lease_until = now() + interval '1 hour' WHERE key = $1`, held); err != nil {
		t.Fatal(err)
	}
	var runErr error
	out := captureStdout(t, func() { runErr = runCmd(t, newReindexCmd(), "") })
	if runErr != nil {
		t.Fatal(runErr)
	}
	want := fmt.Sprintf("updated 0 message(s), extracted text of %d attachment(s)\n1 attachment job(s) are held by another process or wait for a retry; they finish there\n", total)
	if out != want {
		t.Errorf("output %q, want %q", out, want)
	}
	var done int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM attachment_index_state`).Scan(&done); err != nil || done != total {
		t.Errorf("%d done, %v", done, err)
	}
}

func TestExtractorStatus(t *testing.T) {
	if got := extractorStatus(0); got != "" {
		t.Errorf("none: %q", got)
	}
	got := extractorStatus(3)
	if !strings.Contains(got, "PDF extractor unavailable for 3 message(s)") || !strings.Contains(got, "jobs retry attachment_text") || !strings.HasPrefix(got, "\n") {
		t.Errorf("got %q", got)
	}
}

// TestStartJobsOCRPool: with OCR on, serve runs an OCR pool of its own
// beside the main pool: an OCR job and a main job run at the same time
// with one main worker, and neither pool takes the other's kinds; with
// OCR off there is no OCR pool and the log says so, but the main pool
// hands back an OCR job whose lease expired (pklnx/archivum#193).
// Counter-proofs: runPools runs only the main pool (ocr ignored): the OCR
// job never starts and the test fails at "the OCR job did not start";
// startJobs builds a plain pool instead of mainPool: the expired OCR job
// stays running and the test fails.
func TestStartJobsOCRPool(t *testing.T) {
	st, conn := jobsEnv(t)
	started := blockingKind(t)
	var ocrStarted testwait.Signal
	testOCRKinds = []jobs.Kind{{Name: "test_ocr", Handler: func(ctx context.Context, _ jobs.Job) error {
		ocrStarted.Notify()
		<-ctx.Done()
		return ctx.Err()
	}}}
	t.Cleanup(func() { testOCRKinds = nil })
	ctx := context.Background()
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{{Kind: "test", Key: "a", MaxAttempts: 3}, {Kind: "test_ocr", Key: "o", MaxAttempts: 3},
		{Kind: "test_ocr", Key: "dead", MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	// dead: an OCR job whose process died, its lease expired.
	if _, err := conn.Exec(ctx, `UPDATE jobs SET state = 'running', attempts = 1, lease_token = '\x02', lease_until = now() - interval '1 second'
		WHERE kind = 'test_ocr' AND key = 'dead'`); err != nil {
		t.Fatal(err)
	}
	ocrState := func() string {
		t.Helper()
		var state string
		if err := conn.QueryRow(ctx, `SELECT state FROM jobs WHERE kind = 'test_ocr' AND key = 'o'`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}

	// OCR off: the main pool runs, the OCR job waits.
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := &config.Config{JobWorkers: 1, OCR: false}
	woken := started.C()
	stop, err := startJobs(ctx, &app{cfg: cfg, store: st}, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-woken:
	case <-time.After(testwait.Limit(t)):
		stop()
		t.Fatal("the job did not start")
	}
	stop()
	if state := ocrState(); state != store.JobQueued {
		t.Errorf("OCR job with OCR off: %s", state)
	}
	// The main pool reaps before it claims in a pass: dead was handed back
	// before the test job started.
	if state, attempts, leased := jobStateOf(t, conn, "test_ocr", "dead"); state != store.JobQueued || attempts != 1 || leased {
		t.Errorf("expired OCR job with OCR off: %s, %d attempts, leased %v", state, attempts, leased)
	}
	if e := lastError(t, conn, "test_ocr", "dead"); e != jobs.CodeLeaseExpired {
		t.Errorf("expired OCR job: last_error %q", e)
	}
	if !strings.Contains(logs.String(), `msg="attachment OCR off in this process" reason="ARCHIVUM_OCR=off"`) {
		t.Errorf("log with OCR off: %s", logs.String())
	}

	// OCR on: both run at once.
	logs.Reset()
	cfg.OCR = true
	woken, ocrWoken := started.C(), ocrStarted.C()
	stop, err = startJobs(ctx, &app{cfg: cfg, store: st}, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, c := range []struct {
		ch   <-chan struct{}
		what string
	}{{woken, "the main job did not start"}, {ocrWoken, "the OCR job did not start"}} {
		select {
		case <-c.ch:
		case <-time.After(testwait.Limit(t)):
			t.Fatal(c.what)
		}
	}
	stop()
	out := logs.String()
	if !strings.Contains(out, `msg="jobs on" workers=1 kinds=test,attachment_text,attachment_backfill,storage_fold,usage_refresh`) {
		t.Errorf("main pool log: %s", out)
	}
	if !strings.Contains(out, `msg="attachment OCR on" workers=1 kinds=test_ocr,attachment_ocr,attachment_ocr_backfill`) {
		t.Errorf("OCR pool log: %s", out)
	}
	if state := ocrState(); state != store.JobQueued {
		t.Errorf("OCR job after stop: %s", state)
	}
}

// TestReindexLeavesOCRJobs: reindex extracts the text of a scan (no
// text), queues its OCR job with OCR on, and leaves it to serve or worker:
// it runs no OCR kinds itself. Counter-proof: register the OCR kinds in
// reindex's pool (x.RegisterOCR beside x.Register): the OCR job is done
// and the test fails.
func TestReindexLeavesOCRJobs(t *testing.T) {
	_, conn := jobsEnv(t)
	t.Setenv(config.EnvJobWorkers, "0")
	ctx := context.Background()
	blobs, err := blobstore.New(os.Getenv(config.EnvDataDir))
	if err != nil {
		t.Fatal(err)
	}
	raw := "Subject: Scan\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"scan.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(pdftest.Scan("Rechnungsbetrag")) + "\r\n--b--\r\n"
	blob, _, err := blobs.Put(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO messages (sha256, size, stored_path, sent_at, has_attachment, index_version)
		VALUES ($1, 100, $2, timestamptz '2020-01-01', true, $3)`, blob.SHA256, blob.Path, store.IndexVersion); err != nil {
		t.Fatal(err)
	}
	var runErr error
	captureStdout(t, func() { runErr = runCmd(t, newReindexCmd(), "") })
	if runErr != nil {
		t.Fatal(runErr)
	}
	var status string
	var version int
	if err := conn.QueryRow(ctx, `SELECT status, ocr_version FROM attachment_texts WHERE message_sha256 = $1`, blob.SHA256).Scan(&status, &version); err != nil {
		t.Fatal(err)
	}
	if status != "no_text" || version != 0 {
		t.Errorf("after reindex: %s, ocr_version %d", status, version)
	}
	var state string
	var prio int
	if err := conn.QueryRow(ctx, `SELECT state, priority FROM jobs WHERE kind = $1 AND message_sha256 = $2`, store.JobAttachmentOCR, blob.SHA256).Scan(&state, &prio); err != nil {
		t.Fatal(err)
	}
	if state != store.JobQueued || prio != store.PriorityOCRNew {
		t.Errorf("OCR job %s, priority %d", state, prio)
	}
}

// TestOCRStatusLines: the status lines on OCR, by the setting status reads.
func TestOCRStatusLines(t *testing.T) {
	if got := ocrUnavailableStatus(0) + ocrPendingStatus(0, true) + ocrPendingStatus(0, false); got != "" {
		t.Errorf("none: %q", got)
	}
	got := ocrUnavailableStatus(2)
	if !strings.HasPrefix(got, "\n") || !strings.Contains(got, "OCR unavailable for 2 message(s)") || !strings.Contains(got, "jobs retry attachment_ocr") {
		t.Errorf("unavailable: %q", got)
	}
	if got := ocrPendingStatus(5, true); got != "\nattachment OCR: 5 message copies pending, recognised in the background" {
		t.Errorf("on: %q", got)
	}
	if got := ocrPendingStatus(5, false); got != "\nattachment OCR off: 5 message copies with attachments not recognised (ARCHIVUM_OCR=off)" {
		t.Errorf("off: %q", got)
	}
}

// TestAttachmentPendingStatus (#127, part 2): the status line on copies
// whose attachment text waits, none when none waits. Counter-proof: drop
// the zero check: the first case gives a line.
func TestAttachmentPendingStatus(t *testing.T) {
	if got := attachmentPendingStatus(0); got != "" {
		t.Errorf("none: %q", got)
	}
	if got := attachmentPendingStatus(3); got != "\nattachment text: 3 message copies pending, extracted in the background" {
		t.Errorf("pending: %q", got)
	}
}

// TestReindexAddsOfficeText (#127, part 2): reindex upgrades a copy at
// extraction version 1 by adding the text of its DOCX, keeps the row the
// copy had, prints the DOCX in its count, and a second run prints 0.
// Counter-proof: keep store.AttachmentIndexVersion at 1: the copy counts
// as done, nothing is extracted, and the first run prints 0.
func TestReindexAddsOfficeText(t *testing.T) {
	_, conn := jobsEnv(t)
	ctx := context.Background()
	blobs, err := blobstore.New(os.Getenv(config.EnvDataDir))
	if err != nil {
		t.Fatal(err)
	}
	const ctDOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	raw := "Subject: alt\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--b\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=\"liste.csv\"\r\n\r\nArtikel;Preis\r\n" +
		"--b\r\nContent-Type: " + ctDOCX + "\r\nContent-Disposition: attachment; filename=\"Angebot.docx\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(officetest.DOCX(officetest.P("Angebotswort"))) + "\r\n--b--\r\n"
	blob, _, err := blobs.Put(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO messages (sha256, size, stored_path, sent_at, has_attachment, index_version)
		VALUES ($1, 100, $2, timestamptz '2020-01-01', true, $3)`, blob.SHA256, blobstore.RelPath(blob.SHA256), store.IndexVersion); err != nil {
		t.Fatal(err)
	}
	// As a process at version 1 left it: the CSV's row, kept as it is.
	for _, q := range []string{
		`INSERT INTO attachment_index_state (store_id, message_sha256, version) VALUES (0, $1, 1)`,
		`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text) VALUES (0, $1, 1, 'liste.csv', 'ok', 'von Version 1')`,
	} {
		if _, err := conn.Exec(ctx, q, blob.SHA256); err != nil {
			t.Fatal(err)
		}
	}
	run := func() string {
		t.Helper()
		var runErr error
		out := captureStdout(t, func() { runErr = runCmd(t, newReindexCmd(), "") })
		if runErr != nil {
			t.Fatal(runErr)
		}
		return out
	}
	if out := run(); out != "updated 0 message(s), extracted text of 1 attachment(s)\n" {
		t.Errorf("first run: %q", out)
	}
	var csv, docx string
	if err := conn.QueryRow(ctx, `SELECT max(body_text) FILTER (WHERE filename = 'liste.csv'), max(body_text) FILTER (WHERE filename = 'Angebot.docx')
		FROM attachment_texts WHERE message_sha256 = $1`, blob.SHA256).Scan(&csv, &docx); err != nil {
		t.Fatal(err)
	}
	if csv != "von Version 1" || docx != "Angebotswort" {
		t.Errorf("rows: csv %q, docx %q", csv, docx)
	}
	var v int
	if err := conn.QueryRow(ctx, `SELECT version FROM attachment_index_state WHERE message_sha256 = $1`, blob.SHA256).Scan(&v); err != nil || v != store.AttachmentIndexVersion {
		t.Errorf("version %d, %v", v, err)
	}
	if out := run(); out != "updated 0 message(s), extracted text of 0 attachment(s)\n" {
		t.Errorf("second run: %q", out)
	}
}

// TestOCRAtStart: at start, serve and worker queue the OCR backfill only
// with OCR on and copies pending; with none pending nothing is queued, and
// with OCR off nothing is queued and the log says so. Counter-proofs:
// ocrAtStart never enqueues: the "on" case fails; it ignores the setting
// (enqueues when off): the "off" case fails; it ignores the count: the
// "none pending" case fails.
func TestOCRAtStart(t *testing.T) {
	st, conn := jobsEnv(t)
	ctx := context.Background()
	backfills := func() int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND key = $2`, store.JobAttachmentOCRBackfill, store.AttachmentOCRBackfillKey).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	// None pending: nothing queued, nothing said, on or off.
	ocrAtStart(ctx, st, true, log)
	ocrAtStart(ctx, st, false, log)
	if n := backfills(); n != 0 || logs.Len() != 0 {
		t.Fatalf("none pending: %d backfills, log %q", n, logs.String())
	}

	// One copy with a scan not yet tried.
	sha := fmt.Sprintf("%064x", 1)
	if _, err := conn.Exec(ctx, `INSERT INTO messages (sha256, size, stored_path, sent_at, has_attachment, index_version)
		VALUES ($1, 100, 'x', timestamptz '2020-01-01', true, $2)`, sha, store.IndexVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status)
		VALUES (0, $1, 1, 'scan.pdf', 'no_text')`, sha); err != nil {
		t.Fatal(err)
	}

	// OCR off: nothing queued, the log says why.
	ocrAtStart(ctx, st, false, log)
	if n := backfills(); n != 0 {
		t.Errorf("off: %d backfills", n)
	}
	if !strings.Contains(logs.String(), `msg="attachment OCR off: scans are not recognised" message_copies=1 reason="ARCHIVUM_OCR=off"`) {
		t.Errorf("off: log %q", logs.String())
	}

	// OCR on: the backfill is queued once, also when started again.
	logs.Reset()
	ocrAtStart(ctx, st, true, log)
	ocrAtStart(ctx, st, true, log)
	if n := backfills(); n != 1 {
		t.Errorf("on: %d backfills", n)
	}
	if !strings.Contains(logs.String(), "attachment OCR: message copies pending") {
		t.Errorf("on: log %q", logs.String())
	}
}

// TestRunPoolsMainEndsEarly: when the main pool ends early (here at once,
// with an error), runPools stops the OCR pool and returns; the OCR job
// stays queued or is handed back. Counter-proof: run the OCR pool on ctx
// instead of a context that ends with the main pool: runPools never
// returns and the test fails at "runPools did not return".
func TestRunPoolsMainEndsEarly(t *testing.T) {
	st, conn := jobsEnv(t)
	reg := &jobs.Registry{}
	if err := reg.Register(jobs.Kind{Name: "test_ocr", Handler: func(ctx context.Context, _ jobs.Job) error {
		<-ctx.Done()
		return ctx.Err()
	}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{{Kind: "test_ocr", Key: "o", MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ocr := &jobs.Pool{Store: st, Kinds: reg, Workers: 1, Logger: log}
	// No workers: the main pool refuses to run and ends at once.
	main := &jobs.Pool{Store: st, Kinds: &jobs.Registry{}, Workers: 0, Logger: log}
	done := make(chan error, 1)
	go func() { done <- runPools(ctx, main, ocr, log) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "job workers") {
			t.Errorf("runPools: %v", err)
		}
	case <-time.After(testwait.Limit(t)):
		t.Fatal("runPools did not return")
	}
	var state string
	var attempts int
	if err := conn.QueryRow(ctx, `SELECT state, attempts FROM jobs WHERE kind = 'test_ocr'`).Scan(&state, &attempts); err != nil || state != store.JobQueued || attempts != 0 {
		t.Errorf("OCR job: %s, %d attempts, %v", state, attempts, err)
	}
}

// TestWarmStepsStopAtCtx: the compiles run in order and their errors are
// logged; once ctx has ended no further compile starts. Counter-proof:
// drop the ctx check in warmSteps: the OCR compile runs after the cancel
// and the test fails at "after the cancel".
func TestWarmStepsStopAtCtx(t *testing.T) {
	var logs lockedBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	var ran []string
	step := func(name string, err error, then func()) warmStep {
		return warmStep{name, func() error {
			ran = append(ran, name)
			if then != nil {
				then()
			}
			return err
		}}
	}
	warmSteps(context.Background(), log, []warmStep{step("PDF", errors.New("no pdf"), nil), step("OCR", nil, nil)})
	if strings.Join(ran, ",") != "PDF,OCR" || !strings.Contains(logs.String(), "cannot compile the PDF module") ||
		strings.Contains(logs.String(), "OCR module") {
		t.Fatalf("live ctx: ran %v, log %q", ran, logs.String())
	}
	ran = nil
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	warmSteps(ctx, log, []warmStep{step("PDF", nil, cancel), step("OCR", nil, nil)})
	if strings.Join(ran, ",") != "PDF" {
		t.Errorf("after the cancel: ran %v", ran)
	}
	ran = nil
	warmSteps(ctx, log, []warmStep{step("PDF", nil, nil)})
	if len(ran) != 0 {
		t.Errorf("ended ctx: ran %v", ran)
	}
}

// TestRunPoolsEndsDuringWarm: when ctx ends while the modules compile,
// runPools returns at once without waiting for the compile and without
// running a pool. Counter-proof: call warmModules synchronously in
// runPools: it returns only after the compile and the test fails at
// "runPools waited for the compile".
func TestRunPoolsEndsDuringWarm(t *testing.T) {
	st, conn := jobsEnv(t)
	entered, release := make(chan struct{}), make(chan struct{})
	warmModules = func(context.Context, *attachtext.Extractor, *slog.Logger) {
		close(entered)
		<-release
	}
	reg := &jobs.Registry{}
	if err := reg.Register(jobs.Kind{Name: "test_ocr", Handler: func(context.Context, jobs.Job) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueJobs(context.Background(), []store.NewJob{{Kind: "test_ocr", Key: "o", MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ocr := &jobs.Pool{Store: st, Kinds: reg, Workers: 1, Logger: log}
	main := &jobs.Pool{Store: st, Kinds: &jobs.Registry{}, Workers: 1, Logger: log}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runPools(ctx, main, ocr, log) }()
	select {
	case <-entered:
	case <-time.After(testwait.Limit(t)):
		t.Fatal("the compile did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runPools: %v", err)
		}
	case <-time.After(testwait.Limit(t)):
		close(release)
		<-done
		t.Fatal("runPools waited for the compile")
	}
	close(release)
	var state string
	if err := conn.QueryRow(context.Background(), `SELECT state FROM jobs WHERE kind = 'test_ocr'`).Scan(&state); err != nil || state != store.JobQueued {
		t.Errorf("OCR job: %s, %v", state, err)
	}
}

// TestAddressKeysStatus (pklnx/archivum#128, part 1): the status lines of
// the backfill of envelope address keys come from its job's row: none
// without a job or once it is done, "not counted yet" before its first
// run, the estimate while it runs, and the skipped sealed envelopes while
// the row is kept. Counter-proof: show the estimate whatever the state
// (drop the Pending check): the done case gives a line.
func TestAddressKeysStatus(t *testing.T) {
	left := func(n int64) *int64 { return &n }
	for _, c := range []struct {
		name string
		s    store.AddressKeysStatus
		want string
	}{
		{"no job", store.AddressKeysStatus{}, ""},
		{"done", store.AddressKeysStatus{State: "done", Cursor: store.AddressKeysCursor{Left: left(3)}}, ""},
		{"not counted", store.AddressKeysStatus{Pending: true, State: "queued"}, "\naddress keys: envelopes not counted yet, filled in the background"},
		{"running", store.AddressKeysStatus{Pending: true, State: "running", Cursor: store.AddressKeysCursor{Left: left(1200)}}, "\naddress keys: 1200 envelopes left"},
		{"skipped", store.AddressKeysStatus{State: "done", Cursor: store.AddressKeysCursor{Left: left(0), Skipped: 2}},
			"\naddress keys: 2 sealed envelope(s) did not open and have none; see " + commandName() + " verify"},
	} {
		if got := addressKeysStatus(c.s); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestAddressKeysAtStart (pklnx/archivum#128, part 1): a failed backfill
// of envelope address keys is queued again at start with its cursor, and
// says so; a done one stays done (nothing queues it anew). Counter-proof:
// enqueue store.NewJob of the kind with retryFailed instead of
// RetryFailedJobs: the cursor is lost and the done job is queued again.
func TestAddressKeysAtStart(t *testing.T) {
	st, conn := jobsEnv(t)
	ctx := context.Background()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := conn.Exec(ctx, `INSERT INTO jobs (kind, key, priority, max_attempts, state, attempts, payload, last_error, finished_at)
		VALUES ('envelope_address_keys', 'all', 100, 100, 'failed', 100, '{"after": 7, "left": 3}', 'x', now())`); err != nil {
		t.Fatal(err)
	}
	addressKeysAtStart(ctx, st, log)
	var state, payload string
	if err := conn.QueryRow(ctx, `SELECT state, payload::text FROM jobs WHERE kind = 'envelope_address_keys'`).Scan(&state, &payload); err != nil {
		t.Fatal(err)
	}
	if state != store.JobQueued || payload != `{"left": 3, "after": 7}` || !strings.Contains(logs.String(), "queued again") {
		t.Errorf("failed job: %s %s, log %q", state, payload, logs.String())
	}
	if _, err := conn.Exec(ctx, `UPDATE jobs SET state = 'done', finished_at = now() WHERE kind = 'envelope_address_keys'`); err != nil {
		t.Fatal(err)
	}
	addressKeysAtStart(ctx, st, log)
	if err := conn.QueryRow(ctx, `SELECT state FROM jobs WHERE kind = 'envelope_address_keys'`).Scan(&state); err != nil || state != "done" {
		t.Errorf("done job: %s %v", state, err)
	}
}

// TestFailedJobsAtStart: at start, a failed switch of content encryption is
// queued again whatever its error, and so is a job of any kind that failed
// because a text was too long; both keep their cursor. Another failed job
// stays. Neither step needs the other, or the attachment backfill.
//
// Counter-proofs: drop either step; return after an error of the first; call
// it from attachmentsAtStart after its early return (the last part).
func TestFailedJobsAtStart(t *testing.T) {
	st, conn := jobsEnv(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	fail := func() {
		t.Helper()
		exec(`DELETE FROM jobs`)
		exec(`INSERT INTO jobs (kind, key, priority, max_attempts, state, attempts, payload, last_error, finished_at) VALUES
			('content_crypt', 'a7', 0, 100, 'failed', 100, '{"after": "x"}', 'lease expired', now()),
			('attachment_backfill', 'all', 0, 100, 'failed', 100, '{"after": "y"}', 'db 54000', now()),
			('envelope_address_keys', 'all', 0, 100, 'failed', 100, '{"after": 7}', 'x', now())`)
	}
	states := func() string {
		t.Helper()
		var s string
		if err := conn.QueryRow(ctx, `SELECT string_agg(kind || ' ' || state || ' ' || attempts || ' ' || payload::text, ', ' ORDER BY kind) FROM jobs`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const (
		crypt    = `content_crypt queued 0 {"after": "x"}`
		backfill = `attachment_backfill queued 0 {"after": "y"}`
		other    = `envelope_address_keys failed 100 {"after": 7}`
	)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	fail()
	failedJobsAtStart(ctx, st, log)
	if got := states(); got != backfill+", "+crypt+", "+other {
		t.Errorf("jobs: %s", got)
	}
	if !strings.Contains(logs.String(), "kinds=attachment_backfill") || !strings.Contains(logs.String(), "accounts=1") {
		t.Errorf("log: %s", logs.String())
	}

	// The first step fails, the second still runs.
	fail()
	exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	exec(`CREATE TRIGGER refuse BEFORE UPDATE ON jobs FOR EACH ROW WHEN (OLD.last_error = 'db 54000') EXECUTE FUNCTION refuse()`)
	failedJobsAtStart(ctx, st, log)
	if got := states(); !strings.Contains(got, crypt) || !strings.Contains(got, "attachment_backfill failed") {
		t.Errorf("first step refused: %s", got)
	}
	exec(`DROP TRIGGER refuse ON jobs`)

	// The start of the pools, which cannot queue the attachment backfill.
	fail()
	exec(`DELETE FROM jobs WHERE kind = 'attachment_backfill'`)
	exec(`CREATE TRIGGER refuse BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION refuse()`)
	blobs, err := blobstore.New(os.Getenv(config.EnvDataDir))
	if err != nil {
		t.Fatal(err)
	}
	stop, err := startJobs(ctx, &app{store: st, cfg: &config.Config{}}, blobs, log)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if got := states(); !strings.Contains(got, crypt) {
		t.Errorf("start: %s", got)
	}
}
