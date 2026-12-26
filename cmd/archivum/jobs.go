package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
)

// testJobKinds are registered in every main pool, testOCRKinds in every
// OCR pool; only tests set them.
var testJobKinds, testOCRKinds []jobs.Kind

// processExtractor is the attachment text extractor of the process: one
// for all pools, so that PDFs are read one at a time (attachtext reads one
// PDF at a time per process anyway) and the module is compiled once.
var (
	extractorOnce sync.Once
	extractor     *attachtext.Extractor
)

func processExtractor(log *slog.Logger) *attachtext.Extractor {
	extractorOnce.Do(func() { extractor = attachtext.New(log) })
	return extractor
}

// attachmentIndexer runs the attachment text and OCR kinds of the
// process. With OCR on (ARCHIVUM_OCR) its text jobs queue the OCR of
// scans, also in reindex, which runs no OCR itself.
func attachmentIndexer(a *app, blobs *blobstore.Store, log *slog.Logger) *archive.AttachmentIndexer {
	ex := processExtractor(log)
	return &archive.AttachmentIndexer{Store: a.store, Blobs: blobs, Extractor: ex, OCRExtractor: ex, OCR: a.cfg.OCR, Logger: log}
}

// ocrRegistry returns the job kinds of the OCR pool: only the attachment
// OCR kinds, never the kinds of the main pool (pklnx/archivum#23).
func ocrRegistry(x *archive.AttachmentIndexer) (*jobs.Registry, error) {
	r := &jobs.Registry{}
	for _, k := range testOCRKinds {
		if err := r.Register(k); err != nil {
			return nil, err
		}
	}
	if err := x.RegisterOCR(r); err != nil {
		return nil, err
	}
	return r, nil
}

// ocrWorkers is the size of the OCR pool: one OCR job at a time per
// process, beside the main pool, so that a long OCR never holds a slot
// that extracts the text of new mail.
const ocrWorkers = 1

// warmModules compiles the PDF module and then the OCR module (each
// compile takes the process's compile lock, so their memory peaks never
// add up), before the pools claim jobs. A module that does not compile is
// logged once by the extractor when a job needs it; the start goes on.
// Once ctx has ended it starts no further compile. A variable for tests.
var warmModules = func(ctx context.Context, ex *attachtext.Extractor, log *slog.Logger) {
	warmSteps(ctx, log, []warmStep{{"PDF", ex.Warm}, {"OCR", ex.WarmOCR}})
}

// warmStep is one module compile of warmModules.
type warmStep struct {
	module  string
	compile func() error
}

// warmSteps runs the compiles in order and stops before the next one once
// ctx has ended: a start that failed or a stop in the first seconds does
// not compile a module nobody needs. A compile that runs is not cut off;
// its error would stay with the extractor until a restart.
func warmSteps(ctx context.Context, log *slog.Logger, steps []warmStep) {
	for _, s := range steps {
		if ctx.Err() != nil {
			return
		}
		if err := s.compile(); err != nil {
			log.Warn("attachment text: cannot compile the "+s.module+" module", "err", err)
		}
	}
}

// runPools runs the main pool and, when ocr is not nil, the OCR pool,
// until ctx ends or the main pool ends; with OCR on it compiles both
// modules first. When ctx ends during the compiles it returns at once
// without running the pools; a compile that still runs ends on its own
// (the process is stopping).
func runPools(ctx context.Context, main, ocr *jobs.Pool, log *slog.Logger) error {
	if ocr == nil {
		return main.Run(ctx)
	}
	warmed := make(chan struct{})
	go func() {
		defer close(warmed)
		warmModules(ctx, processExtractor(log), log)
	}()
	select {
	case <-warmed:
	case <-ctx.Done():
		return nil
	}
	// The OCR pool ends with the main pool, also when that ends early.
	ocrCtx, stopOCR := context.WithCancel(ctx)
	defer stopOCR()
	ocrDone := make(chan error, 1)
	go func() { ocrDone <- ocr.Run(ocrCtx) }()
	err := main.Run(ctx)
	stopOCR()
	return errors.Join(err, <-ocrDone)
}

// ocrPool returns the OCR pool of a process that runs jobs, nil with OCR
// off.
func ocrPool(a *app, x *archive.AttachmentIndexer, log *slog.Logger) (*jobs.Pool, error) {
	if !a.cfg.OCR {
		return nil, nil
	}
	kinds, err := ocrRegistry(x)
	if err != nil {
		return nil, err
	}
	return &jobs.Pool{Store: a.store, Kinds: kinds, Workers: ocrWorkers, Logger: log}, nil
}

// mainPool returns the main pool of a process that runs jobs (serve or
// worker) with the kinds of jobRegistry. With OCR off no pool of the
// process claims the OCR kinds, so this one reaps them (ReapOnly): a job
// that an OCR pool left running when its process died goes back to the
// queue once its lease has run out, instead of holding its row in the
// storage split for good (pklnx/archivum#193). With OCR on the OCR pool
// reaps them and this pool leaves them alone: it does not know that
// pool's leases.
func mainPool(a *app, kinds *jobs.Registry, x *archive.AttachmentIndexer, log *slog.Logger) (*jobs.Pool, error) {
	p := &jobs.Pool{Store: a.store, Kinds: kinds, Workers: a.cfg.JobWorkers, Logger: log}
	if !a.cfg.OCR {
		reap, err := ocrRegistry(x)
		if err != nil {
			return nil, err
		}
		p.ReapOnly = reap
	}
	return p, nil
}

// storeSplitter runs the storage split and the separations of the process
// (#35, part 3).
func storeSplitter(a *app, blobs *blobstore.Store, log *slog.Logger) *archive.StoreSplitter {
	return &archive.StoreSplitter{Store: a.store, Blobs: blobs, Logger: log, DataDir: a.cfg.DataDir,
		MinFree: a.cfg.Storage.MinFreeDisk, Grace: a.cfg.RetentionFileGrace}
}

// jobRegistry returns the job kinds that serve and worker run: the
// attachment text kinds, those of storage usage, the storage split and
// separation, and the backfill of envelope address keys.
func jobRegistry(x *archive.AttachmentIndexer, sp *archive.StoreSplitter) (*jobs.Registry, error) {
	r := &jobs.Registry{}
	for _, k := range testJobKinds {
		if err := r.Register(k); err != nil {
			return nil, err
		}
	}
	if err := x.Register(r); err != nil {
		return nil, err
	}
	for _, k := range jobs.StorageKinds(x.Store, x.Logger) {
		if err := r.Register(k); err != nil {
			return nil, err
		}
	}
	if err := sp.Register(r); err != nil {
		return nil, err
	}
	for _, k := range jobs.AddressKeyKinds(x.Store, x.Logger) {
		if err := r.Register(k); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Intervals of the storage jobs (#397, part 1).
const (
	storageFoldEvery  = 5 * time.Minute
	usageRefreshEvery = time.Hour
)

// storageSchedule enqueues the storage jobs in every process that runs a
// job pool (serve with workers, worker): storage_fold at start and every
// storageFoldEvery, usage_refresh every usageRefreshEvery. No job queues
// itself again, so this is what keeps them going; several processes
// enqueue the same singletons, which merge. Both pass retryFailed, so a
// job that failed its attempts is queued again at the next tick.
type storageSchedule struct {
	store *store.Store
	log   *slog.Logger
	// fold and refresh deliver the ticks.
	fold, refresh <-chan time.Time
	// enqueued, if set, is called after each enqueue with the kind (tests).
	enqueued func(kind string)
}

// startStorageSchedule runs the schedule with real tickers until the
// returned stop is called.
func startStorageSchedule(ctx context.Context, st *store.Store, log *slog.Logger) (stop func()) {
	fold, refresh := time.NewTicker(storageFoldEvery), time.NewTicker(usageRefreshEvery)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s := &storageSchedule{store: st, log: log, fold: fold.C, refresh: refresh.C}
	go func() {
		defer close(done)
		s.run(ctx)
	}()
	return func() {
		cancel()
		<-done
		fold.Stop()
		refresh.Stop()
	}
}

// run enqueues storage_fold at once, and usage_refresh too as long as no
// snapshot was taken (after the upgrade to 00041), and then both on their
// ticks, until ctx ends. A failed enqueue is logged and waits for the next
// tick.
func (s *storageSchedule) run(ctx context.Context) {
	s.enqueue(ctx, store.StorageFoldJob())
	if at, err := s.store.UsageSnapshotAt(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("cannot read the time of the last usage snapshot", "err", err)
	} else if err == nil && at == nil {
		s.enqueue(ctx, store.UsageRefreshJob())
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.fold:
			s.enqueue(ctx, store.StorageFoldJob())
		case <-s.refresh:
			s.enqueue(ctx, store.UsageRefreshJob())
		}
	}
}

func (s *storageSchedule) enqueue(ctx context.Context, j store.NewJob) {
	if _, err := s.store.EnqueueJobs(ctx, []store.NewJob{j}, true); err != nil && ctx.Err() == nil {
		s.log.Warn("cannot queue a storage job", "kind", j.Kind, "err", err)
	}
	if s.enqueued != nil {
		s.enqueued(j.Kind)
	}
}

// attachmentRepairEvery is how often a process that runs a job pool
// checks the attachment text flags (#539, part 2).
const attachmentRepairEvery = 15 * time.Minute

// attachmentRepair runs the repair of the attachment text flags
// (store.RepairAttachmentText) at start and every attachmentRepairEvery,
// in every process that runs a job pool (serve with workers, worker),
// next to the storage schedule. It catches locations and job ends that a
// process before 1.6.0 writes after the upgrade, and removed done jobs.
// Several processes may run it at once: it only sets flags of messages
// without attachments and enqueues jobs, which merge.
type attachmentRepair struct {
	store *store.Store
	log   *slog.Logger
	// tick delivers the ticks.
	tick <-chan time.Time
	// repaired, if set, is called after each pass (tests).
	repaired func(store.RepairResult, error)
}

// startAttachmentRepair runs the repair with a real ticker until the
// returned stop is called.
func startAttachmentRepair(ctx context.Context, st *store.Store, log *slog.Logger) (stop func()) {
	t := time.NewTicker(attachmentRepairEvery)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r := &attachmentRepair{store: st, log: log, tick: t.C}
	go func() {
		defer close(done)
		r.run(ctx)
	}()
	return func() {
		cancel()
		<-done
		t.Stop()
	}
}

// run repairs at once and then on every tick, until ctx ends. A failed
// pass is logged and waits for the next tick.
func (r *attachmentRepair) run(ctx context.Context) {
	r.pass(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.tick:
			r.pass(ctx)
		}
	}
}

func (r *attachmentRepair) pass(ctx context.Context) {
	res, err := r.store.RepairAttachmentText(ctx)
	switch {
	case err != nil && ctx.Err() == nil:
		r.log.Warn("cannot check the attachment text of locations", "err", err)
	case res.Queued > 0 || res.Cleared > 0:
		r.log.Info("attachment text: repaired locations", "messages_queued", res.Queued, "locations_without_attachment", res.Cleared)
	}
	if r.repaired != nil {
		r.repaired(res, err)
	}
}

// attachmentsAtStart enqueues the attachment backfill (idempotent; a
// queued one keeps its cursor), and logs how many messages wait for their
// attachment text. serve and worker call it at start; it never fails the
// start.
func attachmentsAtStart(ctx context.Context, st *store.Store, log *slog.Logger) {
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{store.AttachmentBackfillJob()}, false); err != nil {
		log.Warn("cannot queue the attachment text of older messages", "err", err)
		return
	}
	if n, err := st.CountAttachmentPending(ctx); err == nil && n > 0 {
		log.Info("attachment text: messages pending, extracted in the background, newest first", "messages", n)
	}
	splitAtStart(ctx, st, log)
	addressKeysAtStart(ctx, st, log)
}

// addressKeysAtStart queues the backfill of envelope address keys again
// when it failed (pklnx/archivum#128): after content keys that were not
// open are fixed and the process restarted. It keeps its cursor. Migration
// 00058 queued it; nothing queues it anew once it is done. It never fails
// the start.
func addressKeysAtStart(ctx context.Context, st *store.Store, log *slog.Logger) {
	n, err := st.RetryFailedJobs(ctx, store.JobEnvelopeAddressKeys)
	if err != nil {
		log.Warn("cannot queue the address keys of older envelopes again", "err", err)
		return
	}
	if n > 0 {
		log.Info("address keys: the failed backfill of older envelopes is queued again")
	}
}

// failedJobsAtStart queues jobs again that would otherwise wait for
// `jobs retry`: those that failed, or wait for a retry, because a text was
// too long for the search index (before 1.16.1 they failed each time), and
// every failed switch of an account's content encryption, whatever its last
// error, since the account stays at "enabling" or "disabling" without it.
// Each keeps its cursor. The two steps do not depend on each other, and
// neither fails the start.
func failedJobsAtStart(ctx context.Context, st *store.Store, log *slog.Logger) {
	if kinds, err := st.RequeueTooLongJobs(ctx); err != nil {
		log.Warn("cannot queue the jobs with a text too long for the search index again", "err", err)
	} else if len(kinds) > 0 {
		log.Info("jobs with a text too long for the search index are queued again", "jobs", len(kinds), "kinds", strings.Join(slices.Compact(kinds), ","))
	}
	if n, err := st.RetryFailedJobs(ctx, store.JobContentCrypt); err != nil {
		log.Warn("cannot queue the failed switches of content encryption again", "err", err)
	} else if n > 0 {
		log.Info("content encryption: the failed switches of accounts are queued again", "accounts", n)
	}
}

// ocrAtStart queues the OCR backfill while message copies wait for OCR
// (idempotent; a queued one keeps its cursor) and logs how many wait.
// With OCR off it queues nothing and says so. serve and worker call it at
// start; it never fails the start.
func ocrAtStart(ctx context.Context, st *store.Store, on bool, log *slog.Logger) {
	n, err := st.CountAttachmentOCRPending(ctx)
	if err != nil {
		log.Warn("cannot count the attachments waiting for OCR", "err", err)
		return
	}
	if n == 0 {
		return
	}
	if !on {
		log.Info("attachment OCR off: scans are not recognised", "message_copies", n, "reason", config.EnvOCR+"=off")
		return
	}
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{store.AttachmentOCRBackfillJob()}, false); err != nil {
		log.Warn("cannot queue the OCR of older scans", "err", err)
		return
	}
	log.Info("attachment OCR: message copies pending, recognised in the background, newest first", "message_copies", n)
}

// splitAtStart queues the storage split while a row of a retired store
// has more than one holding (#35, part 3): after the upgrade, after a
// restore of skipped files, after a run that failed. A running or queued
// split keeps its cursor. It never fails the start.
func splitAtStart(ctx context.Context, st *store.Store, log *slog.Logger) {
	pending, err := st.SplitPending(ctx)
	if err != nil {
		log.Warn("cannot check whether the storage split has work", "err", err)
		return
	}
	if !pending {
		return
	}
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{store.SplitJob()}, true); err != nil {
		log.Warn("cannot queue the storage split", "err", err)
		return
	}
	log.Info("storage split: messages shared between message stores are copied in the background")
}

// startJobs runs the job pool of serve in the background, unless
// ARCHIVUM_JOB_WORKERS is 0. The returned stop cancels it and waits
// until its jobs are released or recorded; call it before the store
// closes.
func startJobs(ctx context.Context, a *app, blobs *blobstore.Store, log *slog.Logger) (stop func(), err error) {
	attachmentsAtStart(ctx, a.store, log)
	failedJobsAtStart(ctx, a.store, log)
	ocrAtStart(ctx, a.store, a.cfg.OCR, log)
	if a.cfg.JobWorkers == 0 {
		log.Info("jobs off in this process", "reason", config.EnvJobWorkers+"=0", "run", "archivum worker")
		return func() {}, nil
	}
	x := attachmentIndexer(a, blobs, log)
	kinds, err := jobRegistry(x, storeSplitter(a, blobs, log))
	if err != nil {
		return nil, err
	}
	pool, err := mainPool(a, kinds, x, log)
	if err != nil {
		return nil, err
	}
	ocr, err := ocrPool(a, x, log)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := runPools(ctx, pool, ocr, log); err != nil {
			log.Error("jobs stopped", "err", err)
		}
	}()
	stopSchedule := startStorageSchedule(ctx, a.store, log)
	stopRepair := startAttachmentRepair(ctx, a.store, log)
	log.Info("jobs on", "workers", a.cfg.JobWorkers, "kinds", strings.Join(kinds.Names(), ","))
	logOCRPool(ocr, log)
	return func() {
		cancel()
		stopSchedule()
		stopRepair()
		<-done
	}, nil
}

// logOCRPool says whether the process recognises scans.
func logOCRPool(ocr *jobs.Pool, log *slog.Logger) {
	if ocr == nil {
		log.Info("attachment OCR off in this process", "reason", config.EnvOCR+"=off")
		return
	}
	log.Info("attachment OCR on", "workers", ocr.Workers, "kinds", strings.Join(ocr.Kinds.Names(), ","))
}

func newWorkerCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "worker",
		Short: "Run only the background jobs (attachment text, OCR of scans, storage usage), without the web server",
		Long: `Run only the background jobs, such as extracting the text of attachments
for search and recognising scanned PDFs (OCR): no web server, SMTP, syncs,
fills, attestations or retention.
` + config.EnvJobWorkers + ` (1 to 8, default 1) sets how many jobs run at a time;
with ` + config.EnvOCR + `=on (the default) one OCR job runs beside them, in a
pool of its own. Run it as a separate process with its own memory limit, and set
` + config.EnvJobWorkers + `=0 for serve, which otherwise runs them itself. Several
workers, also on several hosts, share the queue safely. It stops on SIGTERM
and hands running jobs back to the queue. See docs/guide/operations.md,
"Background jobs".

At start it takes the migration lock, applies pending migrations with
` + config.EnvMigrateOnStart + `=on and checks the schema, as serve does (exit
codes 3 and 4).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if cfg.JobWorkers == 0 {
				return errors.New(config.EnvJobWorkers + "=0: the worker would run no jobs; set it from 1 to 8")
			}
			log := newLogger(cfg.LogLevel)
			// The migration lock, start-up migrations and the schema check
			// (#396), as serve does.
			if err := prepareInstance(cmd.Context(), cfg, log, "worker"); err != nil {
				return err
			}
			a, err := openAppConfig(cmd.Context(), cfg, openNormal)
			if err != nil {
				return err
			}
			defer a.close()
			blobs, ar, err := openArchiveBlobs(cmd.Context(), a, "worker", archive.RoleWriter)
			if err != nil {
				return err
			}
			defer ar.Close()
			x := attachmentIndexer(a, blobs, log)
			kinds, err := jobRegistry(x, storeSplitter(a, blobs, log))
			if err != nil {
				return err
			}
			pool, err := mainPool(a, kinds, x, log)
			if err != nil {
				return err
			}
			ocr, err := ocrPool(a, x, log)
			if err != nil {
				return err
			}
			attachmentsAtStart(cmd.Context(), a.store, log)
			failedJobsAtStart(cmd.Context(), a.store, log)
			ocrAtStart(cmd.Context(), a.store, a.cfg.OCR, log)
			stopSchedule := startStorageSchedule(cmd.Context(), a.store, log)
			defer stopSchedule()
			stopRepair := startAttachmentRepair(cmd.Context(), a.store, log)
			defer stopRepair()
			log.Info("worker on", "workers", a.cfg.JobWorkers, "kinds", strings.Join(kinds.Names(), ","))
			logOCRPool(ocr, log)
			return runPools(cmd.Context(), pool, ocr, log)
		},
	}
}

func newJobsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "Manage background jobs",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "retry KIND",
		Short: "Queue the failed jobs of a kind again",
		Long: `Queue the failed jobs of KIND (for example attachment_text) again, with
their attempts reset. ./archivum status shows how many failed. A job fails after
its kind's attempts, for example when its process crashed each time; retry
after an upgrade that fixes the cause. Written to the audit log as
jobs.retry.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := args[0]
			if !store.ValidJobKind(kind) {
				return fmt.Errorf("%q is not a job kind (lower-case letters, digits and _)", kind)
			}
			a, err := openApp(cmd.Context())
			if err != nil {
				return err
			}
			defer a.close()
			e := cliInstance("jobs.retry")
			e.Detail("kind", kind)
			n, err := a.store.RetryFailedJobs(withCLIAudit(cmd, e), kind)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "queued %d failed %s job(s) again\n", n, kind)
			return nil
		},
	})
	return cmd
}

// jobsStatus is the jobs line of `status`, a second line when PDFs
// failed because the PDF extractor was unavailable in a process, one when
// scans failed because OCR was unavailable, one while message copies wait
// for their attachment text (after an upgrade that adds a format, #127),
// and one while message copies wait for OCR.
func jobsStatus(ctx context.Context, a *app) (string, error) {
	stats, err := a.store.JobStats(ctx)
	if err != nil {
		return "", err
	}
	line := formatJobsStatus(stats)
	n, err := a.store.CountFailedJobsWithCode(ctx, store.JobAttachmentText, archive.CodeExtractorUnavailable)
	if err != nil {
		return "", err
	}
	ocrFailed, err := a.store.CountFailedJobsWithCode(ctx, store.JobAttachmentOCR, archive.CodeOCRUnavailable)
	if err != nil {
		return "", err
	}
	textPending, err := a.store.CountAttachmentPending(ctx)
	if err != nil {
		return "", err
	}
	// While migration 00057 is pending (the upgrade state in which an
	// operator runs status) the OCR columns do not exist yet: no line.
	var pending int64
	if ready, err := a.store.AttachmentOCRReady(ctx); err != nil {
		return "", err
	} else if ready {
		if pending, err = a.store.CountAttachmentOCRPending(ctx); err != nil {
			return "", err
		}
	}
	keys, err := a.store.AddressKeysStatus(ctx)
	if err != nil {
		return "", err
	}
	return line + extractorStatus(n) + ocrUnavailableStatus(ocrFailed) + attachmentPendingStatus(textPending) + ocrPendingStatus(pending, a.cfg.OCR) +
		addressKeysStatus(keys), nil
}

// addressKeysStatus is the line on the backfill of envelope address keys
// (pklnx/archivum#128) while its job is not done, from its payload (an
// estimate; nothing is counted here), and on the sealed envelopes it
// skipped, while its job row is kept.
func addressKeysStatus(s store.AddressKeysStatus) string {
	out := ""
	switch {
	case s.Pending && s.Cursor.Left == nil:
		out = "\naddress keys: envelopes not counted yet, filled in the background"
	case s.Pending:
		out = fmt.Sprintf("\naddress keys: %d envelopes left", *s.Cursor.Left)
	}
	if s.Cursor.Skipped > 0 {
		out += fmt.Sprintf("\naddress keys: %d sealed envelope(s) did not open and have none; see %s verify", s.Cursor.Skipped, commandName())
	}
	return out
}

// attachmentPendingStatus is the line on the message copies whose
// attachment text the backfill has not extracted yet
// (CountAttachmentPending: not those whose job failed); none when no copy
// waits.
func attachmentPendingStatus(pending int64) string {
	if pending == 0 {
		return ""
	}
	return fmt.Sprintf("\nattachment text: %d message copies pending, extracted in the background", pending)
}

// ocrUnavailableStatus is the line on messages whose scans could not be
// recognised because OCR did not compile in the process that ran them.
func ocrUnavailableStatus(failed int64) string {
	if failed == 0 {
		return ""
	}
	return fmt.Sprintf("\nattachment text: OCR unavailable for %d message(s); see the error in the log of serve or worker, "+
		"restart it, then run %s jobs retry %s", failed, commandName(), store.JobAttachmentOCR)
}

// ocrPendingStatus is the line on the message copies that wait for OCR,
// by the setting this command reads (ARCHIVUM_OCR, which Compose passes
// to it as to web and worker); none when no copy waits.
func ocrPendingStatus(pending int64, on bool) string {
	switch {
	case pending == 0:
		return ""
	case on:
		return fmt.Sprintf("\nattachment OCR: %d message copies pending, recognised in the background", pending)
	}
	return fmt.Sprintf("\nattachment OCR off: %d message copies with attachments not recognised (%s=off)", pending, config.EnvOCR)
}

// extractorStatus is the line on messages whose PDFs could not be read
// because the PDF module did not compile in the process that ran them.
func extractorStatus(failed int64) string {
	if failed == 0 {
		return ""
	}
	return fmt.Sprintf("\nattachment text: PDF extractor unavailable for %d message(s); see the error in the log of serve or worker, "+
		"restart it, then run %s jobs retry %s", failed, commandName(), store.JobAttachmentText)
}

func formatJobsStatus(stats []store.JobStat) string {
	if len(stats) == 0 {
		return "jobs: none"
	}
	kinds := make([]string, 0, len(stats))
	for _, s := range stats {
		part := fmt.Sprintf("%s %d queued", s.Kind, s.Queued)
		if s.OldestDue > 0 {
			part += " (oldest " + jobAge(s.OldestDue) + ")"
		}
		for _, c := range []struct {
			n    int64
			what string
		}{{s.Retrying, "retrying"}, {s.Running, "running"}, {s.Failed, "failed"}} {
			if c.n > 0 {
				part += fmt.Sprintf(", %d %s", c.n, c.what)
			}
		}
		kinds = append(kinds, part)
	}
	return "jobs: " + strings.Join(kinds, "; ")
}

// jobAge shows d in its largest units: 45s, 3m, 2h5m, 3d.
func jobAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return config.FormatDuration(d.Round(time.Second))
	case d < 48*time.Hour:
		return config.FormatDuration(d.Truncate(time.Minute))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}
