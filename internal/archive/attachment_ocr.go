package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
)

// CodeOCRUnavailable is the job error of a message whose scans could not
// be recognised because the OCR module (or the PDF module that renders the
// pages) did not compile in that process. The job fails at once; `jobs
// retry attachment_ocr` queues it again after a restart.
const CodeOCRUnavailable = "ocr unavailable"

// OCRExtractor recognises the text of the scanned PDFs among a raw
// message's attachments (attachtext.Extractor; tests use a fake).
type OCRExtractor interface {
	OCR(ctx context.Context, r io.Reader, parts []int, maxText int) ([]attachtext.Result, error)
}

// OCRKinds returns the job kinds of attachment OCR (pklnx/archivum#23),
// to register in a pool of their own with one worker: a long OCR then
// never holds a slot of the pool that extracts the text of new mail.
func (x *AttachmentIndexer) OCRKinds() []jobs.Kind {
	return []jobs.Kind{
		{Name: store.JobAttachmentOCR, Handler: x.extractOCR, MaxAttempts: store.AttachmentOCRMaxAttempts},
		{Name: store.JobAttachmentOCRBackfill, Handler: x.ocrBackfill, MaxAttempts: store.AttachmentOCRBackfillMaxAttempts},
	}
}

// RegisterOCR adds the OCR kinds to r.
func (x *AttachmentIndexer) RegisterOCR(r *jobs.Registry) error {
	for _, k := range x.OCRKinds() {
		if err := r.Register(k); err != nil {
			return err
		}
	}
	return nil
}

// Recognized returns how many attachments this indexer stored OCR text
// for.
func (x *AttachmentIndexer) Recognized() int64 { return x.recognized.Load() }

// extractOCR is the handler of store.JobAttachmentOCR. It reads the parts
// of the copy that wait for OCR, recognises them within what the message
// has left of attachtext.MaxMessageText, and stores the result
// (store.SaveAttachmentOCR), which marks every one of those parts tried:
// with text, without, or not reached in the limits. Results of OCR (a
// timeout, a failure, no text) are not errors. A message that is gone is
// done. A message whose file cannot be opened fails with
// CodeMessageUnreadable and marks nothing tried, so that `jobs retry
// attachment_ocr` tries it again after a restore. A message
// that cannot be read to its end stores what was recognised before the
// break and marks only the parts read whole tried; if a pending part was
// not reached it fails, so that `jobs retry attachment_ocr` can try the
// rest again, else (a message cut off after its pending parts) it is done.
func (x *AttachmentIndexer) extractOCR(ctx context.Context, j jobs.Job) error {
	k := store.MessageKey{Store: j.StoreID, SHA256: j.MessageSHA256}
	if k.SHA256 == "" {
		var ok bool
		if k, ok = store.ParseMessageJobKey(j.Key); !ok {
			return jobs.Permanent(fmt.Errorf("attachment OCR: job key %q names no message", j.Key))
		}
	}
	sha := k.SHA256
	w, err := x.Store.AttachmentOCRPending(ctx, k)
	if err != nil || len(w.Parts) == 0 {
		return err
	}
	m, err := x.Store.GetMessage(ctx, k)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	left := attachtext.MaxMessageText - int(min(w.TextBytes, int64(attachtext.MaxMessageText)))
	if left <= 0 {
		// The message's attachment text is at its limit: nothing to add.
		_, err := x.Store.SaveAttachmentOCR(ctx, k, w, nil)
		return err
	}
	start := time.Now()
	f, err := x.Blobs.OpenMessageIn(k.Store, m.SHA256)
	if err != nil {
		// Nothing is marked tried: the job fails, so that `jobs retry
		// attachment_ocr` tries the scans again once the file is back (a
		// restore, a storage fault), as for a file that breaks off.
		if _, gerr := x.Store.GetMessage(ctx, k); errors.Is(gerr, store.ErrNotFound) {
			return nil // deleted meanwhile, with its file
		}
		x.log().Warn("attachment OCR: cannot read message", "sha256", sha, "err", err)
		return jobs.Permanent(jobs.Code(CodeMessageUnreadable, err))
	}
	results, err := x.OCRExtractor.OCR(ctx, f, w.Parts, left)
	_ = f.Close()
	var readErr error
	switch {
	case errors.Is(err, attachtext.ErrOCRUnavailable), errors.Is(err, attachtext.ErrUnavailable):
		return jobs.Permanent(jobs.Code(CodeOCRUnavailable, err))
	case errors.Is(err, attachtext.ErrBusy):
		// Nothing was recognised: try again later.
		return jobs.Code(CodePDFBusy, err)
	case errors.Is(err, attachtext.ErrMessageRead):
		// Only the parts read whole before the break count as tried. When
		// that is every pending part (a message cut off after them), the
		// job is done; otherwise it fails, so that the rest can be tried
		// again after a restore.
		reached := make([]int, 0, len(w.Parts))
		var mre *attachtext.MessageReadError
		if errors.As(err, &mre) {
			for _, p := range w.Parts {
				if mre.Reached(p) {
					reached = append(reached, p)
				}
			}
		} else {
			for _, r := range results {
				reached = append(reached, r.Part)
			}
		}
		if len(reached) < len(w.Parts) {
			readErr = err
		} else {
			x.log().Warn("attachment OCR: message cut off after its pending attachments", "sha256", sha, "err", err)
		}
		w.Parts = reached
	case err != nil:
		return err
	}
	texts := make([]store.AttachmentText, 0, len(results))
	withText := 0
	for _, r := range results {
		texts = append(texts, store.AttachmentText{Part: r.Part, Filename: r.Filename, Status: string(r.Status), Text: r.Text, PDF: r.PDF})
		if r.Text != "" {
			withText++
		}
		// Never the file name or text: no message content in logs.
		x.log().Debug("attachment OCR", "sha256", sha, "part", r.Part, "status", r.Status)
	}
	wrote, err := x.Store.SaveAttachmentOCR(ctx, k, w, texts)
	if err != nil {
		return err
	}
	if wrote {
		x.recognized.Add(int64(withText))
	}
	x.log().Debug("attachment OCR done", "sha256", sha, "parts", len(w.Parts), "pdfs", len(results), "with_text", withText,
		"stored", wrote, "took", time.Since(start).Round(time.Millisecond))
	if readErr != nil {
		x.log().Warn("attachment OCR: cannot read message to its end", "sha256", sha, "err", readErr)
		return jobs.Permanent(jobs.Code(CodeMessageUnreadable, readErr))
	}
	return nil
}

// ocrBackfill is the handler of store.JobAttachmentOCRBackfill: it
// enqueues the OCR of the next batch of copies that wait for it, newest
// first, and continues from the last of them, until the walk finds none.
func (x *AttachmentIndexer) ocrBackfill(ctx context.Context, j jobs.Job) error {
	var cur store.AttachmentCursor
	if len(j.Payload) > 0 {
		if err := json.Unmarshal(j.Payload, &cur); err != nil {
			x.log().Warn("attachment OCR backfill: unreadable cursor; starting from the newest message", "job", j.ID, "err", err)
			cur = store.AttachmentCursor{}
		}
	}
	limit := x.batch
	if limit <= 0 {
		limit = store.AttachmentBackfillBatch
	}
	n, next, err := x.Store.EnqueueAttachmentOCRBackfill(ctx, cur, limit)
	if err != nil {
		return err
	}
	last := n < limit
	if x.onBatch != nil {
		x.onBatch(n, last)
	}
	if n > 0 {
		x.log().Info("attachment OCR backfill: queued messages", "messages", n)
	}
	if last {
		return nil
	}
	payload, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("attachment OCR backfill cursor: %w", err)
	}
	return jobs.Continue(payload)
}
