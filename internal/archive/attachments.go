package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
)

// CodeExtractorUnavailable is the job error of a message whose PDF could
// not be read because the PDF module did not compile in that process. The
// job fails at once; `jobs retry attachment_text` queues it again after a
// restart.
const CodeExtractorUnavailable = "extractor unavailable"

// CodePDFBusy is the job error of a message whose PDF waited for another
// one past its deadline; the job is retried.
const CodePDFBusy = "pdf busy"

// AttachmentExtractor extracts the text of a raw message's attachments
// (attachtext.Extractor; tests use a fake).
type AttachmentExtractor interface {
	Message(ctx context.Context, r io.Reader, opts attachtext.Options) ([]attachtext.Result, error)
}

// AttachmentIndexer runs the two job kinds of attachment text: one message
// at a time (store.JobAttachmentText), and the backfill that enqueues the
// messages archived before (store.JobAttachmentBackfill). Both are
// idempotent: a message that is done is skipped, and of two writers of the
// same message (a retried job, reindex beside the web server) only the
// first stores its texts. It never writes messages rows.
//
// It also runs the two kinds of attachment OCR (OCRKinds, attachment_ocr.go;
// pklnx/archivum#23), which go into a pool of their own.
type AttachmentIndexer struct {
	Store     *store.Store
	Blobs     *blobstore.Store
	Extractor AttachmentExtractor
	Logger    *slog.Logger
	// OCR is set while OCR is on (ARCHIVUM_OCR): the text job then queues
	// the OCR job of a copy with a PDF without text. Rows are stored the
	// same way either way, so switching OCR on later finds them.
	OCR bool
	// OCRExtractor recognises scans for the OCR kinds.
	OCRExtractor OCRExtractor

	// extracted counts the attachments with text that this indexer
	// stored, recognized those with OCR text.
	extracted, recognized atomic.Int64

	// Test seams.
	batch     int                    // backfill batch size; store.AttachmentBackfillBatch if 0
	afterSave func(sha string)       // after a message's texts are stored
	onBatch   func(n int, last bool) // after a backfill batch was enqueued
}

// Extracted returns how many attachments with text this indexer stored.
func (x *AttachmentIndexer) Extracted() int64 { return x.extracted.Load() }

// Kinds returns the job kinds to register in a pool.
func (x *AttachmentIndexer) Kinds() []jobs.Kind {
	return []jobs.Kind{
		{Name: store.JobAttachmentText, Handler: x.extractMessage, MaxAttempts: store.AttachmentTextMaxAttempts},
		{Name: store.JobAttachmentBackfill, Handler: x.backfill, MaxAttempts: store.AttachmentBackfillMaxAttempts},
	}
}

// Register adds the kinds to r.
func (x *AttachmentIndexer) Register(r *jobs.Registry) error {
	for _, k := range x.Kinds() {
		if err := r.Register(k); err != nil {
			return err
		}
	}
	return nil
}

func (x *AttachmentIndexer) log() *slog.Logger {
	if x.Logger == nil {
		return slog.Default()
	}
	return x.Logger
}

// CodeMessageUnreadable is the job error of a message whose file cannot
// be read while its stored attachment text can be searched: locations
// that do not show that text yet cannot get it without an extraction. The
// job fails at once; `jobs retry attachment_text` queues it again.
const CodeMessageUnreadable = "message file unreadable"

// extractMessage is the handler of store.JobAttachmentText. Results of the
// extraction (a damaged PDF, a timeout, a password) are stored as statuses
// and the job is done; only a cancel (shutdown, a lost lease) and errors
// of the database are errors. A message whose extraction crashed the
// process is retried by the queue up to its attempts, and then fails.
//
// Attachment text per location (#539, part 2): at its start the job reads
// the message's locations that do not show the text yet (needed). It ends
// at once when the message is done at the current version and none is
// needed; otherwise it always extracts, also for a message that is done,
// and stores the texts (unless done) and the flags of needed in one
// transaction. A location inserted after the start is not in needed: its
// save asked this job to run once more (store.NewJob.RequeueIfRunning).
//
// Office files (#127): a copy at version 1 is upgraded by adding the rows
// of its Office parts, and its other rows, the text OCR recognised
// included, stay. Without locations needed, only its Office files are read
// (attachtext.Options.OfficeOnly: no PDF is read again); with locations
// needed, the job extracts in full, so that the time it takes is that of a
// message new to the group, and the store keeps only the Office rows.
func (x *AttachmentIndexer) extractMessage(ctx context.Context, j jobs.Job) error {
	k := store.MessageKey{Store: j.StoreID, SHA256: j.MessageSHA256}
	if k.SHA256 == "" {
		var ok bool
		if k, ok = store.ParseMessageJobKey(j.Key); !ok {
			return jobs.Permanent(fmt.Errorf("attachment text: job key %q names no message", j.Key))
		}
	}
	sha := k.SHA256
	needed, err := x.Store.AttachmentTextNeeded(ctx, k)
	if err != nil {
		return err
	}
	version, err := x.Store.AttachmentIndexState(ctx, k)
	if err != nil {
		return err
	}
	done := version >= store.AttachmentIndexVersion
	if done && len(needed) == 0 {
		return nil
	}
	// A version-1 copy without locations needed: only its Office files
	// are new.
	opts := attachtext.Options{OfficeOnly: !done && version >= 1 && len(needed) == 0}
	m, err := x.Store.GetMessage(ctx, k)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	start := time.Now()
	f, err := x.Blobs.OpenMessageIn(k.Store, m.SHA256)
	if err != nil {
		// Done without text, so that the backfill does not queue it again;
		// as reindex does for bodies. A message whose stored text can be
		// searched fails instead (store.AttachmentTextUnreadable).
		x.log().Warn("attachment text: cannot read message", "sha256", sha, "err", err)
		err := x.Store.AttachmentTextUnreadable(ctx, k, needed)
		if errors.Is(err, store.ErrAttachmentTextUnreadable) {
			return jobs.Permanent(jobs.Code(CodeMessageUnreadable, err))
		}
		return err
	}
	results, err := x.Extractor.Message(ctx, f, opts)
	_ = f.Close()
	switch {
	case errors.Is(err, attachtext.ErrUnavailable):
		return jobs.Permanent(jobs.Code(CodeExtractorUnavailable, err))
	case errors.Is(err, attachtext.ErrBusy):
		// Nothing was read: try again later.
		return jobs.Code(CodePDFBusy, err)
	}
	if err != nil {
		return err
	}
	texts := make([]store.AttachmentText, 0, len(results))
	for _, r := range results {
		texts = append(texts, store.AttachmentText{
			Part: r.Part, Filename: r.Filename, Status: string(r.Status), Text: r.Text, PDF: r.PDF, Office: r.Office,
			OCRCandidate: x.OCR && r.PDF && r.Status == attachtext.StatusNoText,
		})
		// Never the file name or text: no message content in logs.
		x.log().Debug("attachment text", "sha256", sha, "part", r.Part, "status", r.Status)
	}
	saved, err := x.Store.SaveAttachmentTexts(ctx, k, texts, needed, version)
	if err != nil {
		return err
	}
	// Only the rows inserted: an Office row a copy had already adds
	// nothing.
	x.extracted.Add(int64(saved.WithText))
	x.log().Debug("attachment text extracted", "sha256", sha, "attachments", len(results), "with_text", saved.WithText,
		"stored", saved.Stored, "version", version, "office_only", opts.OfficeOnly, "locations", len(needed),
		"took", time.Since(start).Round(time.Millisecond))
	if x.afterSave != nil {
		x.afterSave(sha)
	}
	return nil
}

// backfill is the handler of store.JobAttachmentBackfill: it enqueues the
// next batch of pending messages, newest first, and continues from the
// last of them, until the walk finds none.
func (x *AttachmentIndexer) backfill(ctx context.Context, j jobs.Job) error {
	var cur store.AttachmentCursor
	if len(j.Payload) > 0 {
		if err := json.Unmarshal(j.Payload, &cur); err != nil {
			// A cursor this version cannot read: start again from the
			// newest message; done ones are skipped.
			x.log().Warn("attachment backfill: unreadable cursor; starting from the newest message", "job", j.ID, "err", err)
			cur = store.AttachmentCursor{}
		}
	}
	limit := x.batch
	if limit <= 0 {
		limit = store.AttachmentBackfillBatch
	}
	n, next, err := x.Store.EnqueueAttachmentBackfill(ctx, cur, limit)
	if err != nil {
		return err
	}
	last := n < limit
	if x.onBatch != nil {
		x.onBatch(n, last)
	}
	if n > 0 {
		x.log().Info("attachment backfill: queued messages", "messages", n)
	}
	if last {
		return nil
	}
	payload, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("attachment backfill cursor: %w", err)
	}
	return jobs.Continue(payload)
}
