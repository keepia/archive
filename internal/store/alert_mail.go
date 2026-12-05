package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/keepia/archive/internal/store/db"
)

// Email alerts for admins (#397, part 5). Mail keeps its own state beside
// the webhook's delivery state: mailed_state for syncs and fills,
// mailed_seq and mailed_state for storage (a scope is mailed when its
// state differs from what its last mail said, keepia/archive#13), and
// mail_enqueued_event for loss alerts. After
// its webhook pass, the notifier runs the mail pass (EnqueueDue*Mail): it
// locks the rows whose mail is due by that state alone and enqueues one
// notify_mail job per recipient in the same transaction: admins with a
// confirmed notification address who are not locked. This is the only
// path that enqueues alert mail, so the webhook's state never decides
// which mail goes out. The same transaction moves the row's mail state on
// (mailed_state, mailed_seq; mail_enqueued_event, which also records the
// event for all four outboxes), so the same event is never due twice, and
// the enqueue is insert-only, so a done mail is never sent again. The job checks the
// recipient again at delivery (AlertMailRecipient).

// JobNotifyMail is the job kind of one alert mail to one admin.
const JobNotifyMail = "notify_mail"

// NotifyMailMaxAttempts is how often an alert mail is tried.
const NotifyMailMaxAttempts = 10

// Notification address limits (Profile → Notifications).
const (
	// NotifyCodeTTL is how long a confirmation code is valid.
	NotifyCodeTTL = 30 * time.Minute
	// NotifyCodeMaxTries is the most codes entered per code.
	NotifyCodeMaxTries = 5
	// NotifyCodesPerHour is the most codes sent per user and hour.
	NotifyCodesPerHour = 3
)

// Alert mail kinds: what an AlertMailPayload is about.
const (
	AlertMailSync    = "sync"
	AlertMailFill    = "fill"
	AlertMailLoss    = "loss"
	AlertMailStorage = "storage"
)

// AlertMailPayload is the payload of a notify_mail job: IDs, figures and
// enums, never names, addresses or error texts. The job reads the names
// at delivery.
type AlertMailPayload struct {
	// Event is the event ID, as the webhook has it.
	Event string `json:"event"`
	Kind  string `json:"kind"`
	User  int64  `json:"user"`
	// Account is set for sync, fill and loss alerts; Fill for fills.
	Account int64 `json:"account,omitempty"`
	Fill    int64 `json:"fill,omitempty"`
	// Group is the group of a storage alert; nil for the instance.
	Group *int64 `json:"group,omitempty"`
	// Level is failing or recovered for syncs and fills, the state for
	// storage.
	Level string `json:"level,omitempty"`
	// Since is the start of the streak, the time of the loss or when the
	// storage state was entered.
	Since  *time.Time `json:"since,omitempty"`
	Streak int        `json:"streak,omitempty"`
	// Lost and PresentBefore are the figures of a loss alert.
	Lost          int `json:"lost,omitempty"`
	PresentBefore int `json:"presentBefore,omitempty"`
	// UsedBytes and QuotaBytes are the figures of a storage alert;
	// QuotaBytes is 0 without a quota.
	UsedBytes  int64 `json:"usedBytes,omitempty"`
	QuotaBytes int64 `json:"quotaBytes,omitempty"`
}

// AlertMailEvent is one claimed transition to mail: its event ID and the
// payload (without the user).
type AlertMailEvent struct {
	ID      string
	Payload AlertMailPayload
}

// AlertMail turns a row whose mail is due into the event to mail, or nil
// for none. A nil AlertMail enqueues no mail.
type AlertMail[T any] func(T) *AlertMailEvent

// alertMailKey is the job key of an event's mail to one user.
func alertMailKey(event string, userID int64) string {
	return event + ":" + strconv.FormatInt(userID, 10)
}

// enqueueAlertMail enqueues the jobs of ev for every recipient in q's
// transaction and records ev with mark, which moves the row's mail state
// on, so the row is not due again for ev. A job that exists in any state
// stays as it is.
func enqueueAlertMail(ctx context.Context, q *db.Queries, ev *AlertMailEvent, mark func() error) error {
	if ev == nil {
		return nil
	}
	users, err := q.AlertMailRecipients(ctx)
	if err != nil {
		return err
	}
	queued := false
	for _, u := range users {
		p := ev.Payload
		p.Event, p.User = ev.ID, u
		payload, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if len(payload) > MaxJobPayload {
			return fmt.Errorf("alert mail payload over %d bytes", MaxJobPayload)
		}
		n, err := q.EnqueueJobOnce(ctx, db.EnqueueJobOnceParams{
			Kind: JobNotifyMail, Key: alertMailKey(ev.ID, u), Priority: PriorityNew,
			MaxAttempts: NotifyMailMaxAttempts, Payload: payload,
		})
		if err != nil {
			return fmt.Errorf("enqueue alert mail: %w", err)
		}
		queued = queued || n > 0
	}
	if queued {
		if err := q.NotifyJobs(ctx, JobNotifyMail); err != nil {
			return err
		}
	}
	return mark()
}

// enqueueDue locks the rows whose mail is due (due) and enqueues each
// one's mail with each, in one transaction. It returns how many rows it
// handled; without mail, none.
func enqueueDue[T any](s *Store, ctx context.Context, mail AlertMail[T],
	due func(q *db.Queries) ([]T, error), each func(q *db.Queries, p T, ev *AlertMailEvent) error) (int, error) {
	if mail == nil {
		return 0, nil
	}
	n := 0
	err := s.inTx(ctx, func(q *db.Queries) error {
		rows, err := due(q)
		if err != nil {
			return err
		}
		for _, p := range rows {
			if err := each(q, p, mail(p)); err != nil {
				return err
			}
		}
		n = len(rows)
		return nil
	})
	return n, err
}

// mailedState is the mail state a health event leaves: ok after a
// recovery, failing after a failing mail. p.NotifiedState is what the
// last mail said, so the event is the other state.
func mailedState(p PendingNotification) string {
	if p.NotifiedState == NotifiedFailing {
		return NotifiedOK
	}
	return NotifiedFailing
}

// EnqueueDueSyncMail enqueues the mail of up to limit accounts whose mail
// is due by the mail's own state, whatever the webhook's: failing when
// the streak reached threshold and the last mail said ok, recovered when
// the streak ended and the last mail said failing. The rows it hands mail
// have NotifiedState set to what the last mail said, so mail decides the
// event as for a claim. It returns how many rows it handled.
func (s *Store) EnqueueDueSyncMail(ctx context.Context, threshold, limit int, mail AlertMail[PendingNotification]) (int, error) {
	return enqueueDue(s, ctx, mail, func(q *db.Queries) ([]PendingNotification, error) {
		rows, err := q.DueSyncMail(ctx, db.DueSyncMailParams{Threshold: clampInt32(threshold), MaxRows: clampInt32(limit)})
		if err != nil {
			return nil, err
		}
		out := make([]PendingNotification, 0, len(rows))
		for _, r := range rows {
			out = append(out, PendingNotification{
				AccountID: r.AccountID, FailureStreak: int(r.FailureStreak), FailingSince: r.FailingSince,
				NotifiedState: r.MailedState,
			})
		}
		return out, nil
	}, s.markSyncMail(ctx))
}

// EnqueueDueFillMail is EnqueueDueSyncMail for recurring fills.
func (s *Store) EnqueueDueFillMail(ctx context.Context, threshold, limit int, mail AlertMail[PendingNotification]) (int, error) {
	return enqueueDue(s, ctx, mail, func(q *db.Queries) ([]PendingNotification, error) {
		rows, err := q.DueFillMail(ctx, db.DueFillMailParams{Threshold: clampInt32(threshold), MaxRows: clampInt32(limit)})
		if err != nil {
			return nil, err
		}
		out := make([]PendingNotification, 0, len(rows))
		for _, r := range rows {
			out = append(out, PendingNotification{
				AccountID: r.AccountID, FillID: r.FillID, FailureStreak: int(r.FailureStreak), FailingSince: r.FailingSince,
				NotifiedState: r.MailedState,
			})
		}
		return out, nil
	}, s.markFillMail(ctx))
}

// EnqueueDueLossMail enqueues the mail of up to limit loss alerts younger
// than maxAge whose mail was not enqueued, whether the webhook sent them
// or not. It returns how many rows it handled.
func (s *Store) EnqueueDueLossMail(ctx context.Context, maxAge time.Duration, limit int, mail AlertMail[PendingLossAlert]) (int, error) {
	return enqueueDue(s, ctx, mail, func(q *db.Queries) ([]PendingLossAlert, error) {
		rows, err := q.DueLossMail(ctx, db.DueLossMailParams{MaxAgeSeconds: maxAge.Seconds(), MaxRows: clampInt32(limit)})
		if err != nil {
			return nil, err
		}
		out := make([]PendingLossAlert, 0, len(rows))
		for _, r := range rows {
			out = append(out, PendingLossAlert{
				ID: r.ID, SyncRunID: r.SyncRunID, AccountID: r.AccountID, CreatedAt: r.CreatedAt,
				LossAlert: LossAlert{Lost: int(r.Lost), PresentBefore: int(r.PresentBefore)},
			})
		}
		return out, nil
	}, s.markLossMail(ctx))
}

// EnqueueDueStorageMail enqueues the mail of up to limit scopes with a
// transition not mailed yet whose state differs from what the last mail
// said, whatever the webhook's state: a change and its reversal between
// two passes send nothing. A scope back at ok is mailed only after an
// earlier mail of it. It returns how many rows it handled.
func (s *Store) EnqueueDueStorageMail(ctx context.Context, limit int, mail AlertMail[PendingStorageNotification]) (int, error) {
	return enqueueDue(s, ctx, mail, func(q *db.Queries) ([]PendingStorageNotification, error) {
		rows, err := q.DueStorageMail(ctx, clampInt32(limit))
		if err != nil {
			return nil, err
		}
		out := make([]PendingStorageNotification, 0, len(rows))
		for _, r := range rows {
			out = append(out, PendingStorageNotification{
				ID: r.ID, GroupID: r.GroupID, State: r.State, StateSince: r.StateSince, EventSeq: r.EventSeq,
				GroupQuotaBytes: r.GroupQuotaBytes, UsedBytes: r.UsedBytes,
			})
		}
		return out, nil
	}, s.markStorageMail(ctx))
}

// The marks of each outbox: enqueue a row's mail and record it.

func (s *Store) markSyncMail(ctx context.Context) func(q *db.Queries, p PendingNotification, ev *AlertMailEvent) error {
	return func(q *db.Queries, p PendingNotification, ev *AlertMailEvent) error {
		return enqueueAlertMail(ctx, q, ev, func() error {
			return q.SetSyncMailEnqueued(ctx, db.SetSyncMailEnqueuedParams{AccountID: p.AccountID, Event: &ev.ID, MailedState: mailedState(p)})
		})
	}
}

func (s *Store) markFillMail(ctx context.Context) func(q *db.Queries, p PendingNotification, ev *AlertMailEvent) error {
	return func(q *db.Queries, p PendingNotification, ev *AlertMailEvent) error {
		return enqueueAlertMail(ctx, q, ev, func() error {
			return q.SetFillMailEnqueued(ctx, db.SetFillMailEnqueuedParams{FillID: p.FillID, Event: &ev.ID, MailedState: mailedState(p)})
		})
	}
}

func (s *Store) markLossMail(ctx context.Context) func(q *db.Queries, p PendingLossAlert, ev *AlertMailEvent) error {
	return func(q *db.Queries, p PendingLossAlert, ev *AlertMailEvent) error {
		return enqueueAlertMail(ctx, q, ev, func() error {
			return q.SetLossMailEnqueued(ctx, db.SetLossMailEnqueuedParams{ID: p.ID, Event: &ev.ID})
		})
	}
}

func (s *Store) markStorageMail(ctx context.Context) func(q *db.Queries, p PendingStorageNotification, ev *AlertMailEvent) error {
	return func(q *db.Queries, p PendingStorageNotification, ev *AlertMailEvent) error {
		return enqueueAlertMail(ctx, q, ev, func() error {
			return q.SetStorageMailEnqueued(ctx, db.SetStorageMailEnqueuedParams{ID: p.ID, Event: &ev.ID, EventSeq: p.EventSeq, MailedState: p.State})
		})
	}
}

// AlertRecipient is the recipient of an alert mail at delivery.
type AlertRecipient struct {
	UserID int64
	Name   string
	Email  string
	// Language is the user's UI setting; NotifyLanguage the UI's
	// language when the code was asked for (de or en), empty if unknown.
	Language       string
	NotifyLanguage string
}

// AlertMailRecipient returns the user as a recipient of alert mail: an
// admin, not locked, with a confirmed address. ErrNotFound otherwise.
func (s *Store) AlertMailRecipient(ctx context.Context, userID int64) (*AlertRecipient, error) {
	r, err := s.q.AlertMailRecipient(ctx, userID)
	if isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &AlertRecipient{UserID: r.ID, Name: r.Name, Email: r.NotifyEmail, Language: r.Language, NotifyLanguage: deref(r.NotifyEmailLanguage)}, nil
}

// AlertNames are the names an alert mail shows, as at delivery; empty for
// a removed account or group.
type AlertNames struct {
	Account, Owner, Group string
	// OwnerID is the account's owner, 0 for none; the mail's link depends
	// on whether the recipient is the owner.
	OwnerID int64
}

// AlertMailNames reads the names of p's account, its owner and the owner's
// group, or of p's group for a storage alert.
func (s *Store) AlertMailNames(ctx context.Context, p AlertMailPayload) (AlertNames, error) {
	var n AlertNames
	switch {
	case p.Account != 0:
		r, err := s.q.AlertMailAccountNames(ctx, p.Account)
		if isNoRows(err) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		n = AlertNames{Account: r.AccountName, Owner: r.OwnerName, Group: r.GroupName}
		if r.OwnerID != nil {
			n.OwnerID = *r.OwnerID
		}
		return n, nil
	case p.Group != nil:
		name, err := s.q.AlertMailGroupName(ctx, *p.Group)
		if isNoRows(err) {
			return n, nil
		}
		n.Group = name
		return n, err
	}
	return n, nil
}

// BounceNotifyEmail unconfirms the user's address after a 5.1.x answer at
// RCPT, if it is still email. It reports whether it did.
func (s *Store) BounceNotifyEmail(ctx context.Context, userID int64, email string) (bool, error) {
	n, err := s.q.BounceNotifyEmail(ctx, db.BounceNotifyEmailParams{ID: userID, Email: email})
	return n > 0, err
}

// NotifyEmailState is a user's own notification addresses: the active one,
// which gets alert mail once confirmed, and a new one waiting for its
// code.
type NotifyEmailState struct {
	// Email is the active address, empty without one.
	Email       string
	ConfirmedAt *time.Time
	// BouncedAt is set when a relay refused the address, until it is
	// confirmed again.
	BouncedAt *time.Time
	// PendingEmail is the new address waiting for its code, empty without
	// one.
	PendingEmail string
	// CodeExpiresAt is set while a code for PendingEmail waits to be
	// entered.
	CodeExpiresAt *time.Time
	CodeTries     int
}

// NotifyEmail returns the user's notification address.
func (s *Store) NotifyEmail(ctx context.Context, userID int64) (NotifyEmailState, error) {
	r, err := s.q.NotifyEmailState(ctx, userID)
	if isNoRows(err) {
		return NotifyEmailState{}, ErrNotFound
	}
	if err != nil {
		return NotifyEmailState{}, err
	}
	return NotifyEmailState{
		Email: deref(r.NotifyEmail), ConfirmedAt: r.NotifyEmailConfirmedAt, BouncedAt: r.NotifyEmailBouncedAt,
		PendingEmail: deref(r.NotifyEmailPending), CodeExpiresAt: r.NotifyEmailCodeExpiresAt, CodeTries: int(r.NotifyEmailCodeAttempts),
	}, nil
}

// Errors of the notification address.
var (
	// ErrNotifyAdminOnly: only admins have a notification address.
	ErrNotifyAdminOnly = errors.New("only admins get alert mail")
	// ErrNotifyCodeLimit: NotifyCodesPerHour codes were sent in the last
	// hour; RetryAt says when the next may go.
	ErrNotifyCodeLimit = errors.New("too many codes requested")
	// ErrNotifyNoCode: no address waits for a code, or its code expired.
	ErrNotifyNoCode = errors.New("no valid code; request a new one")
	// ErrNotifyCodeTries: the code was entered wrong NotifyCodeMaxTries
	// times.
	ErrNotifyCodeTries = errors.New("too many wrong codes; request a new one")
	// ErrNotifyWrongCode: the code does not match.
	ErrNotifyWrongCode = errors.New("wrong code")
)

// NotifyCodeLimitError is ErrNotifyCodeLimit with the time the next code
// may be sent.
type NotifyCodeLimitError struct{ RetryAt time.Time }

func (e *NotifyCodeLimitError) Error() string { return ErrNotifyCodeLimit.Error() }
func (e *NotifyCodeLimitError) Unwrap() error { return ErrNotifyCodeLimit }

// NotifyCodeHash is the SHA-256 stored for a confirmation code of the
// user: the code is bound to the user, and never stored itself.
func NotifyCodeHash(userID int64, code string) []byte {
	sum := sha256.Sum256([]byte("mail-archive notify-email code\x00" + strconv.FormatInt(userID, 10) + "\x00" + code))
	return sum[:]
}

// NotifyCodeRequest sets a pending address with a new code.
type NotifyCodeRequest struct {
	Email string
	// CodeHash is the SHA-256 of the code; the code itself is never
	// stored.
	CodeHash []byte
	// Language is the UI's language (de or en), empty if unknown.
	Language string
	Now      time.Time
}

// SetNotifyEmail sets the admin's pending address with a new code, within
// NotifyCodesPerHour codes per hour, and writes the audit entry of ctx (no
// address; replaced when an active or pending address existed). The
// active address stays and keeps getting alert mail until the pending one
// is confirmed. The caller mails the code after the commit.
func (s *Store) SetNotifyEmail(ctx context.Context, userID int64, r NotifyCodeRequest) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := q.LockNotifyEmail(ctx, userID)
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !u.IsAdmin {
			return ErrNotifyAdminOnly
		}
		start, sent := r.Now, 0
		if u.NotifyEmailCodesWindowStart != nil && r.Now.Sub(*u.NotifyEmailCodesWindowStart) < time.Hour {
			start, sent = *u.NotifyEmailCodesWindowStart, int(u.NotifyEmailCodesSent)
		}
		if sent >= NotifyCodesPerHour {
			return &NotifyCodeLimitError{RetryAt: start.Add(time.Hour)}
		}
		p := db.SetNotifyEmailCodeParams{
			ID: userID, Email: r.Email, CodeHash: r.CodeHash, ExpiresAt: r.Now.Add(NotifyCodeTTL),
			WindowStart: start, CodesSent: int16(sent + 1),
		}
		if r.Language != "" {
			p.Language = &r.Language
		}
		if err := q.SetNotifyEmailCode(ctx, p); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil && (u.NotifyEmail != nil || u.NotifyEmailPending != nil) {
			e.Detail("replaced", true)
		}
		return nil
	})
}

// ConfirmNotifyEmail checks codeHash against the code of the pending
// address and makes that address the active one, confirmed, with its
// language. Every call counts a try first, committed on its own; after
// NotifyCodeMaxTries the code is spent. Without a pending address:
// ErrNotifyNoCode. The audit entry of ctx is written only on success.
func (s *Store) ConfirmNotifyEmail(ctx context.Context, userID int64, codeHash []byte, now time.Time) error {
	n, err := s.q.CountNotifyEmailCodeTry(ctx, db.CountNotifyEmailCodeTryParams{ID: userID, MaxTries: NotifyCodeMaxTries})
	if err != nil {
		return err
	}
	tried := n > 0
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := q.LockNotifyEmail(ctx, userID)
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case !u.IsAdmin:
			return ErrNotifyAdminOnly
		case u.NotifyEmailPending == nil || u.NotifyEmailCodeHash == nil || u.NotifyEmailCodeExpiresAt == nil ||
			!now.Before(*u.NotifyEmailCodeExpiresAt):
			return ErrNotifyNoCode
		case !tried:
			return ErrNotifyCodeTries
		case subtle.ConstantTimeCompare(u.NotifyEmailCodeHash, codeHash) != 1:
			if int(u.NotifyEmailCodeAttempts) >= NotifyCodeMaxTries {
				return ErrNotifyCodeTries
			}
			return ErrNotifyWrongCode
		}
		return q.ConfirmNotifyEmail(ctx, userID)
	})
}

// RemoveNotifyEmail removes both addresses, the active and the pending
// one. ErrNotFound if there is neither (no audit entry then).
func (s *Store) RemoveNotifyEmail(ctx context.Context, userID int64) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		return one(q.RemoveNotifyEmail(ctx, userID))
	})
}

// CancelNotifyEmailPending removes the pending address and its code; the
// active address and the count of codes sent in the hour stay. ErrNotFound
// without a pending address (no audit entry then).
func (s *Store) CancelNotifyEmailPending(ctx context.Context, userID int64) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		return one(q.CancelNotifyEmailPending(ctx, userID))
	})
}
