package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pklnx/archivum/internal/store/db"
)

// AttachmentIndexVersion is the version of attachment text extraction. A
// message with attachments is done when its attachment_index_state has at
// least this version. Raising it extracts every message again: the
// backfill's key (AttachmentBackfillKey) changes with it, and its enqueues
// then retry failed jobs.
const AttachmentIndexVersion = 1

// Job kinds of attachment text (registered in internal/archive).
const (
	// JobAttachmentText extracts the text of one copy of a message's
	// attachments; its key is MessageJobKey of the copy, its message the
	// copy.
	JobAttachmentText = "attachment_text"
	// JobAttachmentBackfill enqueues JobAttachmentText for messages
	// archived before, a batch at a time, with a cursor in its payload.
	JobAttachmentBackfill = "attachment_backfill"
	// AttachmentTextMaxAttempts is how often a message's extraction is
	// claimed before it fails: a message whose extraction crashed the
	// process three times is skipped (the crash-loop guard).
	AttachmentTextMaxAttempts = 3
	// AttachmentBackfillMaxAttempts is the backfill's.
	AttachmentBackfillMaxAttempts = 5
	// AttachmentBackfillBatch is how many messages one backfill run
	// enqueues.
	AttachmentBackfillBatch = 1000
)

// PriorityBackfillCursor is the priority of the backfill job itself: after
// its children (PriorityBackfill), so that it runs again only when its
// batch has been claimed, and the queue holds about one batch.
const PriorityBackfillCursor = PriorityBackfill + 1

// AttachmentBackfillKey is the key of the backfill job of the current
// version.
var AttachmentBackfillKey = fmt.Sprintf("v%d", AttachmentIndexVersion)

// attachmentTextJob is the job of a copy of a message stored with
// attachments: each copy gets its own (#35).
func attachmentTextJob(k MessageKey, priority int) NewJob {
	return NewJob{
		Kind: JobAttachmentText, Key: MessageJobKey(k), MessageSHA256: k.SHA256, StoreID: k.Store,
		Priority: priority, MaxAttempts: AttachmentTextMaxAttempts,
	}
}

// AttachmentBackfillJob is the backfill job that serve, worker and reindex
// enqueue at start: from the newest message (an empty payload), after its
// children. A backfill that is queued keeps its cursor.
func AttachmentBackfillJob() NewJob {
	return NewJob{
		Kind: JobAttachmentBackfill, Key: AttachmentBackfillKey, Priority: PriorityBackfillCursor,
		MaxAttempts: AttachmentBackfillMaxAttempts,
	}
}

// AttachmentIndexed reports whether a copy's attachments are done at the
// current version.
func (s *Store) AttachmentIndexed(ctx context.Context, k MessageKey) (bool, error) {
	v, err := s.q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: k.Store})
	return v >= AttachmentIndexVersion, err
}

// AttachmentText is the extracted text of one attachment.
type AttachmentText struct {
	Part     int
	Filename string
	// Status is one of the statuses of package attachtext.
	Status string
	// Text is set for the statuses ok and truncated only.
	Text string
	// PDF is set when the attachment was read as a PDF. A no_text row
	// that is not a PDF is stored as tried by OCR (AttachmentOCRVersion),
	// so it never waits for OCR (pklnx/archivum#23).
	PDF bool
	// OCRCandidate asks SaveAttachmentTexts to queue the copy's OCR job
	// (JobAttachmentOCR) with the texts: set for a PDF without text while
	// OCR is on. It is not stored.
	OCRCandidate bool
}

// ocrVersion is the ocr_version a text is inserted with: tried for a
// no_text row that is not a PDF, else 0.
func (t AttachmentText) ocrVersion() int16 {
	if t.Status == "no_text" && !t.PDF {
		return AttachmentOCRVersion
	}
	return 0
}

// AttachmentTextNeeded returns the ids of the message's locations that do
// not show its attachment text yet (attachment_text_ok false). The job
// reads them at its start: an extraction that starts afterwards may set
// them (SaveAttachmentTexts).
func (s *Store) AttachmentTextNeeded(ctx context.Context, k MessageKey) ([]int64, error) {
	return s.q.AttachmentTextNeeded(ctx, db.AttachmentTextNeededParams{Sha256: k.SHA256, StoreID: k.Store})
}

// SaveAttachmentTexts stores the result of an extraction that started
// after the locations needed existed, in one transaction: those locations
// show the attachment text from now on (the ones deleted meanwhile are
// left out), and, unless the message is done at the current version
// already, it is marked done with its texts, which replace those of an
// older version. It returns whether the texts were stored: false without
// an error when another writer finished the message first (the texts are
// dropped, the flags are set all the same) or the message is gone
// (nothing is written). When it stores texts of which one is an
// OCRCandidate, it queues the copy's OCR job in the same transaction.
func (s *Store) SaveAttachmentTexts(ctx context.Context, k MessageKey, texts []AttachmentText, needed []int64) (bool, error) {
	stored := false
	err := s.inTx(ctx, func(q *db.Queries) error {
		stored = false
		// The account of an account store first (the content trigger's
		// lock, #22), as a purge locks it before the rows; then the
		// locations, as a deletion locks them before the message and its
		// state row.
		if err := lockStoreAccounts(ctx, q, k.Store); err != nil {
			return err
		}
		if err := setAttachmentTextOK(ctx, q, needed); err != nil {
			return err
		}
		// The texts take the form of their row, read under its lock: a
		// conversion of the row ends before, or waits for the texts.
		form, err := q.LockMessageForText(ctx, db.LockMessageForTextParams{Sha256: k.SHA256, StoreID: k.Store})
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		n, err := q.MarkAttachmentsIndexed(ctx, db.MarkAttachmentsIndexedParams{Sha256: k.SHA256, StoreID: k.Store, Version: AttachmentIndexVersion})
		if err != nil || n == 0 {
			return err
		}
		if err := q.DeleteAttachmentTexts(ctx, db.DeleteAttachmentTextsParams{Sha256: k.SHA256, StoreID: k.Store}); err != nil {
			return err
		}
		if form > 0 {
			sealed, err := s.sealAttachments(ctx, q, k, texts)
			if err != nil {
				return err
			}
			for i, t := range texts {
				if err := q.InsertSealedAttachmentText(ctx, db.InsertSealedAttachmentTextParams{
					StoreID: k.Store, Sha256: k.SHA256, PartIndex: int32(t.Part), Status: t.Status, //nolint:gosec // part indexes stay below 1000
					CryptKeyID: sealed[i].keyID, Sealed: sealed[i].sealed, Tokens: sealed[i].tokens, OcrVersion: t.ocrVersion(),
				}); err != nil {
					return fmt.Errorf("insert attachment text %d: %w", t.Part, err)
				}
			}
			stored = true
			return queueOCR(ctx, q, k, texts)
		}
		for _, t := range texts {
			var body *string
			if t.Status == "ok" || t.Status == "truncated" {
				body = &t.Text
			}
			if err := q.InsertAttachmentText(ctx, db.InsertAttachmentTextParams{
				StoreID: k.Store, Sha256: k.SHA256, PartIndex: int32(t.Part), Filename: t.Filename, Status: t.Status, BodyText: body, //nolint:gosec // part indexes stay below 1000
				OcrVersion: t.ocrVersion(),
			}); err != nil {
				return fmt.Errorf("insert attachment text %d: %w", t.Part, err)
			}
		}
		stored = true
		return queueOCR(ctx, q, k, texts)
	})
	if state, ok := SQLState(err); ok && state == "23503" {
		// foreign_key_violation: the message was deleted meanwhile.
		return false, nil
	}
	return stored, err
}

// queueOCR queues the copy's OCR job when one of the texts stored is an
// OCR candidate. An OCR job of the copy that runs now read its parts
// before these texts: it runs once more afterwards (RequeueIfRunning).
func queueOCR(ctx context.Context, q *db.Queries, k MessageKey, texts []AttachmentText) error {
	for _, t := range texts {
		if t.OCRCandidate {
			j := attachmentOCRJob(k, PriorityOCRNew)
			j.RequeueIfRunning = true
			if _, err := enqueueJobs(ctx, q, []NewJob{j}, false); err != nil {
				return fmt.Errorf("queue attachment OCR: %w", err)
			}
			return nil
		}
	}
	return nil
}

func setAttachmentTextOK(ctx context.Context, q *db.Queries, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := q.SetAttachmentTextOK(ctx, ids); err != nil {
		return fmt.Errorf("set attachment text flags: %w", err)
	}
	return nil
}

// ErrAttachmentTextUnreadable is returned by AttachmentTextUnreadable for
// a message whose stored attachment text could be searched but whose file
// cannot be read: no new extraction can start, so the locations needed
// stay as they are.
var ErrAttachmentTextUnreadable = errors.New("message file unreadable")

// errAttachmentTextRace: another writer marked the message done during
// AttachmentTextUnreadable; nothing was written.
var errAttachmentTextRace = errors.New("attachment text: the message was done meanwhile; try again")

// AttachmentTextUnreadable records, in one transaction, that a message's
// file could not be read for the extraction that should cover the
// locations needed. A message that is not done is marked done without
// text, as before, and a done message without searchable text needs none:
// in both cases nothing can be searched, so those locations show the
// (empty) text from now on. A done message with searchable text returns
// ErrAttachmentTextUnreadable and changes nothing.
func (s *Store) AttachmentTextUnreadable(ctx context.Context, k MessageKey, needed []int64) error {
	err := s.inTx(ctx, func(q *db.Queries) error {
		v, err := q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: k.Store})
		if err != nil {
			return err
		}
		if v >= AttachmentIndexVersion {
			searchable, err := q.AttachmentTextSearchable(ctx, db.AttachmentTextSearchableParams{Sha256: k.SHA256, StoreID: k.Store})
			if err != nil {
				return err
			}
			if searchable {
				return ErrAttachmentTextUnreadable
			}
		}
		if err := setAttachmentTextOK(ctx, q, needed); err != nil {
			return err
		}
		if v >= AttachmentIndexVersion {
			return nil
		}
		n, err := q.MarkAttachmentsIndexed(ctx, db.MarkAttachmentsIndexedParams{Sha256: k.SHA256, StoreID: k.Store, Version: AttachmentIndexVersion})
		if err != nil {
			return err
		}
		if n == 0 {
			// Another writer finished it since the version was read: undo,
			// and the job's retry decides again.
			return errAttachmentTextRace
		}
		// Texts of an older version cannot be searched any more.
		return q.DeleteAttachmentTexts(ctx, db.DeleteAttachmentTextsParams{Sha256: k.SHA256, StoreID: k.Store})
	})
	if state, ok := SQLState(err); ok && state == "23503" {
		return nil // the message was deleted meanwhile
	}
	return err
}

// Batches of the repair; the queue's a variable for tests.
const repairNoAttachmentBatch = 10000

var repairQueueBatch int32 = 1000

// RepairResult tells what one pass of RepairAttachmentText did.
type RepairResult struct {
	// Cleared counts the locations of messages without attachments that
	// now show their (empty) attachment text.
	Cleared int64
	// Queued counts the messages whose attachment_text job was queued.
	Queued int
}

// RepairAttachmentText checks the invariant of the attachment text flags
// against the data (#539, part 2): every location with
// attachment_text_ok false belongs to a message whose attachment_text job
// is queued, running or failed, or that is not done at the current version
// (the backfill's). It runs at the start of every process that runs the
// attachment jobs and every 15 minutes there. It
//
//   - sets the flag on the locations of messages without attachments, as
//     an insert does, since there is nothing to show; and
//   - queues the job at PriorityBackfill for every message that breaks the
//     invariant: a location or a job end written by a process before
//     1.6.0, or a done job that was removed. Failed jobs stay failed.
//
// Both walk only message_locations_attachment_pending_idx, which in
// steady state holds the few locations whose job is pending or failed.
func (s *Store) RepairAttachmentText(ctx context.Context) (RepairResult, error) {
	var res RepairResult
	for {
		n, err := s.q.RepairAttachmentTextNoAttachment(ctx, repairNoAttachmentBatch)
		res.Cleared += n
		if err != nil {
			return res, fmt.Errorf("attachment text repair: %w", err)
		}
		if n < repairNoAttachmentBatch {
			break
		}
	}
	var after MessageKey
	for {
		var shas []db.ListAttachmentTextRepairRow
		err := s.inTx(ctx, func(q *db.Queries) error {
			var err error
			shas, err = q.ListAttachmentTextRepair(ctx, db.ListAttachmentTextRepairParams{
				After: after.SHA256, AfterStore: after.Store, Version: AttachmentIndexVersion, RowLimit: repairQueueBatch,
			})
			if err != nil || len(shas) == 0 {
				return err
			}
			jobs := make([]NewJob, len(shas))
			for i, r := range shas {
				jobs[i] = attachmentTextJob(MessageKey{Store: r.StoreID, SHA256: r.MessageSha256}, PriorityBackfill)
			}
			_, err = enqueueJobs(ctx, q, jobs, false)
			return err
		})
		if err != nil {
			return res, fmt.Errorf("attachment text repair: %w", err)
		}
		res.Queued += len(shas)
		if len(shas) < int(repairQueueBatch) {
			return res, nil
		}
		last := shas[len(shas)-1]
		after = MessageKey{Store: last.StoreID, SHA256: last.MessageSha256}
	}
}

// AttachmentCursor is the position of the backfill: the last copy it
// enqueued, by (sort_at, sha256, store), newest first. The zero value
// starts at the newest message. A cursor written before message stores
// has no store: store 0, the only store then, so it skips nothing.
type AttachmentCursor struct {
	SortAt time.Time `json:"sort_at"`
	SHA256 string    `json:"sha256"`
	Store  int64     `json:"store,omitempty"`
}

// EnqueueAttachmentBackfill enqueues JobAttachmentText with
// PriorityBackfill for up to limit pending messages after the cursor,
// newest first, in one transaction, and returns how many it walked and the
// new cursor. Messages that are done, or whose job is queued, running or
// failed, are skipped.
func (s *Store) EnqueueAttachmentBackfill(ctx context.Context, after AttachmentCursor, limit int) (int, AttachmentCursor, error) {
	p := db.ListAttachmentPendingParams{Version: AttachmentIndexVersion, RowLimit: clampInt32(limit)}
	if after.SHA256 != "" {
		p.AfterSortAt, p.AfterSha, p.AfterStore = &after.SortAt, &after.SHA256, &after.Store
	}
	var walked int
	next := after
	err := s.inTx(ctx, func(q *db.Queries) error {
		rows, err := q.ListAttachmentPending(ctx, p)
		if err != nil || len(rows) == 0 {
			return err
		}
		// In the walk's order, so that the jobs' IDs, which break the tie
		// of priority and due time in the claim, keep it: newest first.
		jobs := make([]NewJob, 0, len(rows))
		for _, r := range rows {
			jobs = append(jobs, attachmentTextJob(MessageKey{Store: r.StoreID, SHA256: r.Sha256}, PriorityBackfill))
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

// CountAttachmentPending counts the messages with attachments whose text
// is not extracted yet, without those whose job failed.
func (s *Store) CountAttachmentPending(ctx context.Context) (int64, error) {
	return s.q.CountAttachmentPending(ctx, AttachmentIndexVersion)
}

// CountFailedJobsWithCode counts the failed jobs of kind whose last error
// is code.
func (s *Store) CountFailedJobsWithCode(ctx context.Context, kind, code string) (int64, error) {
	return s.q.CountFailedJobsWithCode(ctx, db.CountFailedJobsWithCodeParams{Kind: kind, Code: code})
}

// maxAttachmentMatches is how many messages a query may match by their
// attachments for the search to take them as a list; with more, it checks
// the attachments of each message it walks. A variable for tests.
var maxAttachmentMatches = 5000

// attachmentMatches fills the attachment arm of a query: the messages of
// the scope whose attachment text matches, or the walk when there are too
// many.
func (s *Store) attachmentMatches(ctx context.Context, p *db.SearchMessagesParams) error {
	if p.Query == nil {
		return nil
	}
	p.AttShas = []string{}
	if len(p.Accounts) == 0 {
		return nil
	}
	shas, err := s.q.AttachmentMatches(ctx, db.AttachmentMatchesParams{
		Query: *p.Query, Accounts: p.Accounts, RowLimit: int32(maxAttachmentMatches) + 1, //nolint:gosec // small
		QueryTokens: p.QueryTokens, QueryKeyTokens: p.QueryKeyTokens, TokenKeys: p.TokenKeys,
		ScopeAllFolderAccounts: p.ScopeAllFolderAccounts, ScopeFolderAccounts: p.ScopeFolderAccounts, ScopeFolders: p.ScopeFolders, ScopeAfter: p.After, ScopeBefore: p.Before,
	})
	if err != nil {
		return fmt.Errorf("attachment matches: %w", err)
	}
	if len(shas) > maxAttachmentMatches {
		p.AttWalk, p.AttShas = true, nil
	} else {
		p.AttShas = append(p.AttShas, shas...)
	}
	return nil
}
