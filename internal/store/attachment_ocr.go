package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/pklnx/archivum/internal/store/db"
)

// OCR of scanned PDF attachments (pklnx/archivum#23, part 2): a PDF whose
// text extraction gave no text (status no_text) is recognised in the
// background, and its text goes into the same attachment_texts row. The
// row's ocr_version records the attempt: 0 means not tried yet
// (attachment_texts_ocr_pending_idx holds those rows), AttachmentOCRVersion
// that OCR looked at it, with or without text found.

// AttachmentOCRVersion is the version of OCR an attempt records in
// ocr_version. A no_text row that is not a PDF is inserted with it, so it
// never waits for OCR. A new text extraction inserts its PDF rows with 0
// again, so OCR runs again by itself.
const AttachmentOCRVersion = 1

// Job kinds of attachment OCR (registered in internal/archive, in a pool of
// their own so that a long OCR never delays the text of new mail).
const (
	// JobAttachmentOCR recognises the scanned PDFs of one copy of a
	// message; its key is MessageJobKey of the copy, its message the copy.
	JobAttachmentOCR = "attachment_ocr"
	// JobAttachmentOCRBackfill enqueues JobAttachmentOCR for the copies
	// whose rows wait for OCR, a batch at a time, with a cursor in its
	// payload (AttachmentCursor).
	JobAttachmentOCRBackfill = "attachment_ocr_backfill"
	// AttachmentOCRMaxAttempts is how often a copy's OCR is claimed before
	// it fails: the crash-loop guard, as for the text.
	AttachmentOCRMaxAttempts = 3
	// AttachmentOCRBackfillMaxAttempts is the backfill's.
	AttachmentOCRBackfillMaxAttempts = 5
)

// PriorityOCRNew is the priority of the OCR of new mail: after the other
// work of new mail (PriorityNew), which /healthz/jobs watches, before the
// backfills (PriorityBackfill). OCR is slow by design, so it never turns
// /healthz/jobs degraded.
const PriorityOCRNew = 10

// AttachmentOCRBackfillKey is the key of the OCR backfill job of the
// current version.
var AttachmentOCRBackfillKey = fmt.Sprintf("ocr-v%d", AttachmentOCRVersion)

// attachmentOCRJob is the OCR job of a copy of a message.
func attachmentOCRJob(k MessageKey, priority int) NewJob {
	return NewJob{
		Kind: JobAttachmentOCR, Key: MessageJobKey(k), MessageSHA256: k.SHA256, StoreID: k.Store,
		Priority: priority, MaxAttempts: AttachmentOCRMaxAttempts,
	}
}

// AttachmentOCRBackfillJob is the OCR backfill job that serve and worker
// enqueue at start while copies wait for OCR (CountAttachmentOCRPending):
// from the newest message, after its children. A backfill that is queued
// keeps its cursor.
func AttachmentOCRBackfillJob() NewJob {
	return NewJob{
		Kind: JobAttachmentOCRBackfill, Key: AttachmentOCRBackfillKey, Priority: PriorityBackfillCursor,
		MaxAttempts: AttachmentOCRBackfillMaxAttempts,
	}
}

// AttachmentOCRWork is what an OCR job reads at its start: the parts of
// the copy that wait for OCR, the extraction state's version they belong
// to, and the bytes of attachment text the copy holds.
type AttachmentOCRWork struct {
	Parts []int
	// Version is the copy's attachment_index_state version.
	Version int16
	// TextBytes counts the copy's attachment text (sealed texts by their
	// sealed size, a little more than their text).
	TextBytes int64
}

// AttachmentOCRPending reads the work of a copy's OCR job. No parts: there
// is nothing to do (another job did it, or the copy is gone).
func (s *Store) AttachmentOCRPending(ctx context.Context, k MessageKey) (AttachmentOCRWork, error) {
	var w AttachmentOCRWork
	err := s.inTx(ctx, func(q *db.Queries) error {
		parts, err := q.AttachmentOCRPending(ctx, db.AttachmentOCRPendingParams{StoreID: k.Store, Sha256: k.SHA256})
		if err != nil {
			return err
		}
		w.Parts = make([]int, len(parts))
		for i, p := range parts {
			w.Parts[i] = int(p)
		}
		if w.Version, err = q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: k.Store}); err != nil {
			return err
		}
		w.TextBytes, err = q.AttachmentTextBytes(ctx, db.AttachmentTextBytesParams{StoreID: k.Store, Sha256: k.SHA256})
		return err
	})
	return w, err
}

// SaveAttachmentOCR stores the result of an OCR job that read w at its
// start, in one transaction, with the lock order of SaveAttachmentTexts:
// the account of an account store, then the message row FOR SHARE, whose
// form (plaintext or sealed) the texts take. A text with status ok or
// truncated replaces its row's no_text; every other part of w.Parts (no
// text found, OCR failed or timed out, not a PDF after all, not reached)
// keeps its status. All of w.Parts are marked tried
// (AttachmentOCRVersion). Only rows that still wait for OCR are written:
// a part another writer, a new extraction, a deletion or a conversion got
// first is left as it is, and its text dropped. Nothing is written when
// the copy is gone or its extraction state no longer holds the rows of w
// (a new extraction; rowsKept). It returns whether it wrote a row.
func (s *Store) SaveAttachmentOCR(ctx context.Context, k MessageKey, w AttachmentOCRWork, texts []AttachmentText) (bool, error) {
	if len(w.Parts) == 0 {
		return false, nil
	}
	texts, err := s.fitAttachments(ctx, texts)
	if err != nil {
		return false, err
	}
	var wrote bool
	err = s.inTx(ctx, func(q *db.Queries) error {
		wrote = false
		if err := lockStoreAccounts(ctx, q, k.Store); err != nil {
			return err
		}
		form, err := q.LockMessageForText(ctx, db.LockMessageForTextParams{Sha256: k.SHA256, StoreID: k.Store})
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		v, err := q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: k.Store})
		if err != nil {
			return err
		}
		// The rows w was read from are gone after a full re-extraction;
		// an upgrade from version 1 to 2 only added rows (#127).
		if !rowsKept(w.Version, v) || v < 1 {
			return nil
		}
		var withText []AttachmentText
		for _, t := range texts {
			if (t.Status == "ok" || t.Status == "truncated") && t.Text != "" && slices.Contains(w.Parts, t.Part) {
				withText = append(withText, t)
			}
		}
		if form > 0 && len(withText) > 0 {
			sealed, err := s.sealAttachments(ctx, q, k, withText)
			if err != nil {
				return err
			}
			for i, t := range withText {
				n, err := q.SetSealedAttachmentOCRText(ctx, db.SetSealedAttachmentOCRTextParams{
					Status: t.Status, CryptKeyID: sealed[i].keyID, Sealed: sealed[i].sealed, Tokens: sealed[i].tokens,
					OcrVersion: AttachmentOCRVersion, StoreID: k.Store, Sha256: k.SHA256, PartIndex: int32(t.Part), //nolint:gosec // part indexes stay below 1000
				})
				if err != nil {
					return fmt.Errorf("attachment OCR text %d: %w", t.Part, err)
				}
				wrote = wrote || n > 0
			}
		} else {
			for _, t := range withText {
				n, err := q.SetAttachmentOCRText(ctx, db.SetAttachmentOCRTextParams{
					Status: t.Status, BodyText: t.Text, OcrVersion: AttachmentOCRVersion,
					StoreID: k.Store, Sha256: k.SHA256, PartIndex: int32(t.Part), //nolint:gosec // part indexes stay below 1000
				})
				if err != nil {
					return fmt.Errorf("attachment OCR text %d: %w", t.Part, err)
				}
				wrote = wrote || n > 0
			}
		}
		parts := make([]int32, len(w.Parts))
		for i, p := range w.Parts {
			parts[i] = int32(p) //nolint:gosec // part indexes stay below 1000
		}
		n, err := q.MarkAttachmentOCRTried(ctx, db.MarkAttachmentOCRTriedParams{
			OcrVersion: AttachmentOCRVersion, StoreID: k.Store, Sha256: k.SHA256, Parts: parts,
		})
		if err != nil {
			return fmt.Errorf("attachment OCR tried: %w", err)
		}
		wrote = wrote || n > 0
		return nil
	})
	return wrote, err
}

// EnqueueAttachmentOCRBackfill enqueues JobAttachmentOCR with
// PriorityBackfill for up to limit copies after the cursor that wait for
// OCR, newest first, in one transaction, and returns how many it walked
// and the new cursor. Copies whose OCR job is queued, running or failed
// are skipped.
func (s *Store) EnqueueAttachmentOCRBackfill(ctx context.Context, after AttachmentCursor, limit int) (int, AttachmentCursor, error) {
	p := db.ListAttachmentOCRPendingParams{RowLimit: clampInt32(limit)}
	if after.SHA256 != "" {
		p.AfterSortAt, p.AfterSha, p.AfterStore = &after.SortAt, &after.SHA256, &after.Store
	}
	var walked int
	next := after
	err := s.inTx(ctx, func(q *db.Queries) error {
		rows, err := q.ListAttachmentOCRPending(ctx, p)
		if err != nil || len(rows) == 0 {
			return err
		}
		// In the walk's order, so that the jobs' IDs keep it in the claim:
		// newest first.
		jobs := make([]NewJob, 0, len(rows))
		for _, r := range rows {
			jobs = append(jobs, attachmentOCRJob(MessageKey{Store: r.StoreID, SHA256: r.Sha256}, PriorityBackfill))
		}
		if _, err := enqueueJobs(ctx, q, jobs, false); err != nil {
			return err
		}
		last := rows[len(rows)-1]
		walked, next = len(rows), AttachmentCursor{SortAt: derefTime(last.SortAt), SHA256: last.Sha256, Store: last.StoreID}
		return nil
	})
	if err != nil {
		return 0, after, err
	}
	return walked, next, nil
}

// AttachmentOCRReady reports whether the database has the OCR columns of
// migration 00057. `status` reads them only then: with the migration
// still pending, a new binary must still show the rest of its status.
func (s *Store) AttachmentOCRReady(ctx context.Context) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_attribute
		WHERE attrelid = to_regclass('attachment_texts') AND attname = 'ocr_version' AND NOT attisdropped)`).Scan(&ok)
	return ok, err
}

// CountAttachmentOCRPending counts the message copies with a part that
// waits for OCR, without those whose OCR job failed.
func (s *Store) CountAttachmentOCRPending(ctx context.Context) (int64, error) {
	return s.q.CountAttachmentOCRPending(ctx)
}
