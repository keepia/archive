package store

import (
	"context"
	"time"

	"github.com/pklnx/archivum/internal/store/db"
)

// HealthEffect tells FinishSyncRun how a run changes the account's sync
// health.
type HealthEffect int

// Health effects of a sync run.
const (
	// HealthUnchanged: import runs and syncs cancelled by a shutdown.
	HealthUnchanged HealthEffect = iota
	// HealthSuccess: an ok run, or a partial one in which every folder
	// synced; the login worked.
	HealthSuccess
	// HealthFailure: a failed run extends the failure streak.
	HealthFailure
	// HealthFolders: a partial run in which SyncRun.FailedFolders did not
	// sync. It extends the streak, unless each of them synced since the
	// streak began and in the run before: then it ends it, so single
	// failures of different folders never add up.
	HealthFolders
)

// Notified states: what the notifier last announced about an account.
const (
	NotifiedOK      = "ok"
	NotifiedFailing = "failing"
)

// Health states of an account, as shown in the API and /healthz/sync.
const (
	HealthOK      = "ok"
	HealthFailing = "failing"
	HealthStale   = "stale"
)

// SyncHealth is the failure streak of one IMAP account.
type SyncHealth struct {
	AccountID int64
	Name      string
	OwnerID   *int64
	Enabled   bool
	CreatedAt time.Time
	// SyncInterval is the account's own sync interval, as in Account.
	SyncInterval  *time.Duration
	FailureStreak int
	// FailingSince is the start of the current streak; nil without one.
	FailingSince  *time.Time
	LastSuccessAt *time.Time
	NotifiedState string
	// GroupID is the owner's customer group, nil without an owner: the
	// storage gate pauses syncs per group (#397).
	GroupID *int64
}

// State is the account's health: failing when the last alertAfter syncs
// failed, stale when no sync succeeded within StaleAfter(every), else ok.
// every is the account's effective sync interval, 0 when the schedule does
// not sync it (then it is never stale). The time counts from the last
// success, or the account's creation if none ever did, but not from before
// busySince: the start of the running sync, or now while the account is
// queued. So a long sync does not make its own account stale, nor the
// accounts waiting behind it, but a hung one still does. Disabled accounts
// are always ok: they are not synced.
func (h *SyncHealth) State(alertAfter int, every time.Duration, busySince *time.Time, now time.Time) string {
	since := h.CreatedAt
	if h.LastSuccessAt != nil {
		since = *h.LastSuccessAt
	}
	return HealthState(h.Enabled, h.FailureStreak, since, alertAfter, every, busySince, now)
}

// HealthState is the health of something that runs on a schedule, an IMAP
// account's syncs or a recurring fill's runs: ok while disabled, failing
// when streak reached alertAfter, stale when every is set and nothing
// succeeded for StaleAfter(every) since lastOK (the last success, or the
// start if none ever did) or busySince, whichever is later.
func HealthState(enabled bool, streak int, lastOK time.Time, alertAfter int, every time.Duration, busySince *time.Time, now time.Time) string {
	switch {
	case !enabled:
		return HealthOK
	case streak >= alertAfter:
		return HealthFailing
	case every > 0:
		since := lastOK
		if busySince != nil && busySince.After(since) {
			since = *busySince
		}
		if now.Sub(since) > StaleAfter(every) {
			return HealthStale
		}
	}
	return HealthOK
}

// StaleAfter is how long an account synced every interval may go without a
// successful sync before it is stale: two intervals, at least one interval
// plus an hour, so that short intervals leave room for a slow sync.
func StaleAfter(every time.Duration) time.Duration {
	return max(2*every, every+time.Hour)
}

// SyncHealth returns the health of the IMAP accounts that are not removed,
// of all users or, with owner set, of one user, by account ID.
func (s *Store) SyncHealth(ctx context.Context, owner *int64) (map[int64]*SyncHealth, error) {
	rows, err := s.q.SyncHealth(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*SyncHealth, len(rows))
	for _, r := range rows {
		h := &SyncHealth{
			AccountID: r.ID, Name: r.Name, OwnerID: r.OwnerID, Enabled: r.Enabled, CreatedAt: r.CreatedAt,
			SyncInterval:  secondsToInterval(r.SyncIntervalSeconds),
			FailureStreak: int(r.FailureStreak), LastSuccessAt: r.LastSuccessAt, NotifiedState: r.NotifiedState,
			GroupID: r.GroupID,
		}
		if h.FailureStreak > 0 {
			h.FailingSince = r.FailingSince
		}
		out[r.ID] = h
	}
	return out, nil
}

// CountFailingByOwner returns, per owner ID, how many enabled accounts
// failed their last threshold syncs, or whose recurring fill failed its
// last threshold runs.
func (s *Store) CountFailingByOwner(ctx context.Context, threshold int) (map[int64]int64, error) {
	rows, err := s.q.CountFailingByOwner(ctx, clampInt32(threshold))
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int64, len(rows))
	for _, r := range rows {
		if r.OwnerID != nil {
			out[*r.OwnerID] = r.Failing
		}
	}
	return out, nil
}

// PendingNotification is an alert or a recovery claimed for delivery.
type PendingNotification struct {
	AccountID int64
	Account   string
	Owner     string
	// FillID and Mailbox are set for a recurring fill: its ID and the
	// IMAP user name it imports from.
	FillID        int64
	Mailbox       string
	FailureStreak int
	// FailingSince is the start of the streak the message is about; for a
	// recovery, of the streak that ended.
	FailingSince *time.Time
	// NotifiedState is what was last announced: "ok" for a pending alert,
	// "failing" for a pending recovery.
	NotifiedState string
	Attempts      int
	// FirstErrorAt is when the first delivery attempt failed.
	FirstErrorAt *time.Time
	LastError    string
}

// ClaimNotifications leases up to limit announcements that are due, for
// leaseFor. Until the lease expires, no other notifier claims them, and
// only the lease token can finish them.
func (s *Store) ClaimNotifications(ctx context.Context, lease []byte, leaseFor time.Duration, threshold, limit int) ([]PendingNotification, error) {
	rows, err := s.q.ClaimNotifications(ctx, db.ClaimNotificationsParams{
		Lease: lease, LeaseSeconds: leaseFor.Seconds(), Threshold: clampInt32(threshold), MaxRows: clampInt32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]PendingNotification, 0, len(rows))
	for _, r := range rows {
		out = append(out, PendingNotification{
			AccountID: r.AccountID, Account: r.AccountName, Owner: r.OwnerName, FailureStreak: int(r.FailureStreak),
			FailingSince: r.FailingSince, NotifiedState: r.NotifiedState, Attempts: int(r.NotifyAttempts),
			FirstErrorAt: r.NotifyFirstErrorAt, LastError: r.LastError,
		})
	}
	return out, nil
}

// FinishNotification records that state was announced (or given up, with
// errMsg) and releases the lease. It returns ErrNotFound if the lease was
// lost.
func (s *Store) FinishNotification(ctx context.Context, accountID int64, lease []byte, state, errMsg string) error {
	return one(s.q.FinishNotification(ctx, db.FinishNotificationParams{
		AccountID: accountID, Lease: lease, NotifiedState: state, NotifyError: errMsg,
	}))
}

// DeferNotification records a failed delivery attempt, schedules the next
// one and releases the lease. It returns ErrNotFound if the lease was lost.
func (s *Store) DeferNotification(ctx context.Context, accountID int64, lease []byte, next time.Time, errMsg string) error {
	return one(s.q.DeferNotification(ctx, db.DeferNotificationParams{
		AccountID: accountID, Lease: lease, NextAt: next, NotifyError: errMsg,
	}))
}
