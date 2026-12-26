package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/timerange"
)

// AttachmentIndexVersion is the version of attachment text extraction. A
// message with attachments is done when its attachment_index_state has at
// least this version. Raising it makes every copy below it pending: the
// backfill's key (AttachmentBackfillKey) changes with it, and the backfill
// enqueues them; copies whose job failed wait for `jobs retry
// attachment_text`. Version 2 (#127) only adds the rows of Office parts: a
// copy at 1 is upgraded by adding rows (rowsKept), never by replacing them.
// The next full re-extraction (2 → 3) needs MarkAttachmentsIndexed as a
// conditional upsert again (ON CONFLICT … DO UPDATE … WHERE version <
// EXCLUDED.version).
const AttachmentIndexVersion = 2

// Three places assume that the only step is 1 → 2: the n == 0 branch of
// SaveAttachmentTexts, which calls upgrade from 1; the v >= 1 tests of
// AttachmentTextUnreadable (both, the second one upgrades by adding the
// Office rows); and OfficeOnly in extractMessage (internal/archive), which
// reads only the Office files of every copy from version 1 on. Raising
// AttachmentIndexVersion stops the build here until all three are reviewed
// for the new step (and rowsKept knows it); then change the 2 in both lines.
const (
	_ = uint(AttachmentIndexVersion - 2)
	_ = uint(2 - AttachmentIndexVersion)
)

// rowsKept reports whether the rows written at version read are still the
// copy's rows at version now: the same version, or version 1 upgraded to
// 2, which only added the rows of Office parts (#127).
func rowsKept(read, now int16) bool { return read == now || read == 1 && now == 2 }

// The limits of one message's attachment texts when rows are added to a
// copy (version 1 to 2, #127): the store's copies of
// attachtext.MaxAttachments and attachtext.MaxMessageText, which the store
// does not import (TestAddCapsMatchExtractor keeps them equal).
const (
	AttachmentMaxRows  = 20
	AttachmentMaxBytes = 1 << 20
)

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

// AttachmentIndexState returns the version a copy's attachments are done
// at: 0 when they are not, AttachmentIndexVersion or more when they are
// done at the current version. The job passes it to SaveAttachmentTexts.
func (s *Store) AttachmentIndexState(ctx context.Context, k MessageKey) (int16, error) {
	return s.q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: k.Store})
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
	// Office is set for an Office document or a candidate for one
	// (attachtext.Result.Office): the rows new in version 2, the only ones
	// added to a copy at version 1. It is not stored.
	Office bool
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

// SavedTexts tells what SaveAttachmentTexts stored.
type SavedTexts struct {
	// Stored is set when texts were stored: in full, or added to a copy at
	// version 1.
	Stored bool
	// WithText counts the rows inserted that carry text.
	WithText int
}

// SaveAttachmentTexts stores the result of an extraction that started
// after the locations needed existed, and when the copy was at version read
// (AttachmentIndexState), in one transaction: those locations show the
// attachment text from now on (the ones deleted meanwhile are left out),
// and, unless the copy is done at the current version already, it is
// marked done with its texts:
//
//   - read 0 (full): the texts replace any of an older version. When the
//     copy got a state of version 1 since read (an older process beside
//     this one, #127), the texts are added as for read 1, so that nothing
//     that process wrote is replaced; at the current version, they are
//     dropped.
//   - read 1 (add, #127): only the texts of Office parts are added, after
//     the copy's rows and within what they left of AttachmentMaxRows and
//     AttachmentMaxBytes; its rows, the text OCR recognised included, stay
//     as they are, and an Office row already there is kept.
//
// Stored is false without an error when another writer finished the copy
// first (the texts are dropped, the flags are set all the same) or the
// message is gone (nothing is written). When it inserts a text that is an
// OCRCandidate, it queues the copy's OCR job in the same transaction.
func (s *Store) SaveAttachmentTexts(ctx context.Context, k MessageKey, texts []AttachmentText, needed []int64, read int16) (SavedTexts, error) {
	texts, err := s.fitAttachments(ctx, texts)
	if err != nil {
		return SavedTexts{}, err
	}
	cuts, err := s.officeCuts(ctx, k, texts)
	if err != nil {
		return SavedTexts{}, err
	}
	var saved SavedTexts
	err = s.inTx(ctx, func(q *db.Queries) error {
		saved = SavedTexts{}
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
		w := textWriter{s: s, q: q, k: k, form: form, cuts: cuts}
		switch {
		case read >= AttachmentIndexVersion:
			return nil
		case read >= 1 && rowsKept(read, AttachmentIndexVersion):
			return w.upgrade(ctx, read, texts, &saved)
		}
		n, err := q.MarkAttachmentsIndexed(ctx, db.MarkAttachmentsIndexedParams{Sha256: k.SHA256, StoreID: k.Store, Version: AttachmentIndexVersion})
		if err != nil {
			return err
		}
		if n == 0 {
			// The copy got a state since read: a version-1 state written by
			// an older process is upgraded by adding rows; one at the
			// current version is done.
			return w.upgrade(ctx, 1, texts, &saved)
		}
		if err := q.DeleteAttachmentTexts(ctx, db.DeleteAttachmentTextsParams{Sha256: k.SHA256, StoreID: k.Store}); err != nil {
			return err
		}
		inserted := make([]AttachmentText, 0, len(texts))
		for _, t := range texts {
			ok, err := w.insert(ctx, t)
			if err != nil {
				return err
			}
			if ok {
				inserted = append(inserted, t)
				if t.Text != "" {
					saved.WithText++
				}
			}
		}
		saved.Stored = true
		return queueOCR(ctx, q, k, inserted)
	})
	if state, ok := SQLState(err); ok && state == "23503" {
		// foreign_key_violation: the message was deleted meanwhile.
		return SavedTexts{}, nil
	}
	return saved, err
}

// textWriter inserts the attachment texts of a copy in the form of its
// row (LockMessageForText), in a transaction.
type textWriter struct {
	s    *Store
	q    *db.Queries
	k    MessageKey
	form int16
	// cuts are the checked cuts of Office texts, by part (officeCuts).
	cuts map[int]string
}

// insert inserts t, plaintext or sealed, and reports whether a row was
// inserted: false when the copy has a row of that part already.
func (w textWriter) insert(ctx context.Context, t AttachmentText) (bool, error) {
	var n int64
	var err error
	if w.form > 0 {
		var sealed []sealedAttachment
		if sealed, err = w.s.sealAttachments(ctx, w.q, w.k, []AttachmentText{t}); err != nil {
			return false, err
		}
		n, err = w.q.InsertSealedAttachmentText(ctx, db.InsertSealedAttachmentTextParams{
			StoreID: w.k.Store, Sha256: w.k.SHA256, PartIndex: int32(t.Part), Status: t.Status, //nolint:gosec // part indexes stay below 1000
			CryptKeyID: sealed[0].keyID, Sealed: sealed[0].sealed, Tokens: sealed[0].tokens, OcrVersion: t.ocrVersion(),
		})
	} else {
		var body *string
		if t.Status == "ok" || t.Status == "truncated" {
			body = &t.Text
		}
		n, err = w.q.InsertAttachmentText(ctx, db.InsertAttachmentTextParams{
			StoreID: w.k.Store, Sha256: w.k.SHA256, PartIndex: int32(t.Part), Filename: t.Filename, Status: t.Status, BodyText: body, //nolint:gosec // part indexes stay below 1000
			OcrVersion: t.ocrVersion(),
		})
	}
	if err != nil {
		return false, fmt.Errorf("insert attachment text %d: %w", t.Part, err)
	}
	return n > 0, nil
}

// upgrade moves the copy from version from to the current one and adds
// the texts of its Office parts (#127). Nothing is written when the copy
// is not at from any more: another writer got there first.
func (w textWriter) upgrade(ctx context.Context, from int16, texts []AttachmentText, saved *SavedTexts) error {
	n, err := w.q.UpgradeAttachmentsIndexed(ctx, db.UpgradeAttachmentsIndexedParams{
		Version: AttachmentIndexVersion, Sha256: w.k.SHA256, StoreID: w.k.Store, FromVersion: from,
	})
	if err != nil || n == 0 {
		return err
	}
	saved.Stored = true
	return w.addOffice(ctx, texts, saved)
}

// addOffice adds the texts of Office parts after the copy's rows, in part
// order, as attachtext.Message would have kept them after those rows: up to
// AttachmentMaxRows rows and AttachmentMaxBytes of text in all, a text cut
// at a rune boundary to what is left (status truncated), and no row once
// nothing is left. The usage is read under the row's lock FOR SHARE, which
// an OCR save of the copy at the same moment does not wait for: the copy
// can then end a little over AttachmentMaxBytes, by at most that OCR text,
// which only search reads.
func (w textWriter) addOffice(ctx context.Context, texts []AttachmentText, saved *SavedTexts) error {
	use, err := w.q.AttachmentTextUsage(ctx, db.AttachmentTextUsageParams{StoreID: w.k.Store, Sha256: w.k.SHA256})
	if err != nil {
		return err
	}
	rows, bytes := use.TextRows, use.TextBytes
	inserted := make([]AttachmentText, 0, len(texts))
	for _, t := range texts {
		if !t.Office {
			continue
		}
		if rows >= AttachmentMaxRows || bytes >= AttachmentMaxBytes {
			break
		}
		if left := AttachmentMaxBytes - bytes; int64(len(t.Text)) > left {
			cut := w.cuts[t.Part]
			if cut == "" || int64(len(cut)) > left {
				// Less is left than officeCuts saw, and the transaction is
				// no place for a check: cut to what always fits.
				cut = truncateUTF8(t.Text, int(min(left, alwaysFits)))
			}
			if cut == "" {
				break // not even its first character fits: no empty truncated row
			}
			t.Text, t.Status = cut, "truncated"
		}
		ok, err := w.insert(ctx, t)
		if err != nil {
			return err
		}
		if !ok {
			continue // the row is there already (#127, part 1)
		}
		rows++
		bytes += int64(len(t.Text))
		if t.Text != "" {
			saved.WithText++
		}
		inserted = append(inserted, t)
	}
	return queueOCR(ctx, w.q, w.k, inserted)
}

// truncateUTF8 cuts s to at most n bytes at a rune boundary.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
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
// ErrAttachmentTextUnreadable and changes nothing. A copy at version 1
// (#127) keeps its rows: without locations needed it is marked done at the
// current version as it is (its Office files cannot be read now); with
// locations needed and searchable text it is treated as done.
func (s *Store) AttachmentTextUnreadable(ctx context.Context, k MessageKey, needed []int64) error {
	err := s.inTx(ctx, func(q *db.Queries) error {
		v, err := q.AttachmentIndexVersion(ctx, db.AttachmentIndexVersionParams{Sha256: k.SHA256, StoreID: k.Store})
		if err != nil {
			return err
		}
		if v >= 1 && (v >= AttachmentIndexVersion || len(needed) > 0) {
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
		if v >= 1 {
			// Its rows stay: only the Office rows of version 2 are missing.
			n, err := q.UpgradeAttachmentsIndexed(ctx, db.UpgradeAttachmentsIndexedParams{
				Version: AttachmentIndexVersion, Sha256: k.SHA256, StoreID: k.Store, FromVersion: v,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				return errAttachmentTextRace
			}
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
// has no store: store 0, the only store then, so it skips nothing. As JSON
// (the job's payload) it carries the exact SortAt (attachmentCursorJSON).
type AttachmentCursor struct {
	SortAt time.Time
	SHA256 string
	Store  int64
}

// attachmentCursorJSON is AttachmentCursor in a job's payload. SortAt is
// written by timerange.FormatPosition.
type attachmentCursorJSON struct {
	SortAt string `json:"sort_at"`
	SHA256 string `json:"sha256"`
	Store  int64  `json:"store,omitempty"`
}

// MarshalJSON writes the position exactly.
func (c AttachmentCursor) MarshalJSON() ([]byte, error) {
	return json.Marshal(attachmentCursorJSON{SortAt: timerange.FormatPosition(c.SortAt), SHA256: c.SHA256, Store: c.Store})
}

// UnmarshalJSON reads what MarshalJSON writes, and the payloads written
// before it. Without sort_at, as in the first job of a backfill, SortAt is
// the zero time.
func (c *AttachmentCursor) UnmarshalJSON(b []byte) error {
	var in attachmentCursorJSON
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	var at time.Time
	if in.SortAt != "" {
		var err error
		if at, err = timerange.ParsePosition(in.SortAt); err != nil {
			return err
		}
	}
	*c = AttachmentCursor{SortAt: at, SHA256: in.SHA256, Store: in.Store}
	return nil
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
		ScopeAddressAccounts: p.ScopeAddressAccounts, ScopeAddressKeys: p.ScopeAddressKeys, ScopeAddressFrom: p.ScopeAddressFrom, ScopeAddressUntil: p.ScopeAddressUntil,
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
