package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store/db"
)

// Job priorities: lower runs first.
const (
	// PriorityNew is work caused by new mail.
	PriorityNew = 0
	// PriorityBackfill is work for mail archived before.
	PriorityBackfill = 100
)

// Job states.
const (
	JobQueued  = "queued"
	JobRunning = "running"
	JobDone    = "done"
	JobFailed  = "failed"
)

// JobsChannel is the channel EnqueueJobs notifies, with the kind as payload.
const JobsChannel = "mail_archive_jobs"

// JobListenerApp is the application_name of a pool's LISTEN connection.
const JobListenerApp = "mail-archive jobs listener"

// MaxJobPayload is the largest payload in bytes: a cursor or identifiers,
// never message content.
const MaxJobPayload = 1024

// maxJobKey is the longest job key in characters.
const maxJobKey = 200

var jobKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// ValidJobKind reports whether kind is a valid job kind name: a lower-case
// letter, then up to 39 lower-case letters, digits or underscores.
func ValidJobKind(kind string) bool { return jobKindPattern.MatchString(kind) }

// NewJob is a job to enqueue.
type NewJob struct {
	Kind string
	// Key identifies the job within its kind (a SHA-256, "v1"); never
	// message content.
	Key string
	// MessageSHA256 is the message the job is about, if any, in the
	// message store StoreID: deleting that copy deletes the job.
	MessageSHA256 string
	StoreID       int64
	Priority      int
	MaxAttempts   int
	// RunAfter is when the job becomes due; zero means now (the
	// database's clock).
	RunAfter time.Time
	// Payload is a cursor or identifiers (JSON); nil means {}.
	Payload json.RawMessage
	// RequeueIfRunning asks a job of the key that is running now to run
	// once more after this run (opt-in per enqueue): it gets the lower
	// priority, and FinishJob queues it again instead of marking it done;
	// after a handler error RetryJob queues it again at once and takes the
	// attempt back. A failed job stays failed, and a lost lease, a release
	// at shutdown and a continue drop the request.
	RequeueIfRunning bool
}

func (j *NewJob) params(retryFailed bool) (db.EnqueueJobParams, error) {
	switch {
	case !ValidJobKind(j.Kind):
		return db.EnqueueJobParams{}, fmt.Errorf("job kind %q is not valid", j.Kind)
	case j.Key == "" || len([]rune(j.Key)) > maxJobKey:
		return db.EnqueueJobParams{}, fmt.Errorf("job key of kind %s must have 1 to %d characters", j.Kind, maxJobKey)
	case j.MaxAttempts < 1 || j.MaxAttempts > 100:
		return db.EnqueueJobParams{}, fmt.Errorf("job kind %s: max attempts must be 1 to 100", j.Kind)
	case j.Priority < math.MinInt16 || j.Priority > math.MaxInt16:
		return db.EnqueueJobParams{}, fmt.Errorf("job kind %s: priority out of range", j.Kind)
	case len(j.Payload) > MaxJobPayload:
		return db.EnqueueJobParams{}, fmt.Errorf("job kind %s: payload over %d bytes", j.Kind, MaxJobPayload)
	}
	p := db.EnqueueJobParams{
		Kind: j.Kind, Key: j.Key, StoreID: j.StoreID, Priority: int16(j.Priority), MaxAttempts: int16(j.MaxAttempts),
		Payload: j.Payload, RetryFailed: retryFailed, RequeueRunning: j.RequeueIfRunning,
	}
	if p.Payload == nil {
		p.Payload = []byte("{}")
	}
	if j.MessageSHA256 != "" {
		p.MessageSha256 = &j.MessageSHA256
	}
	if !j.RunAfter.IsZero() {
		p.RunAfter = &j.RunAfter
	}
	return p, nil
}

// EnqueueJobs enqueues jobs in one transaction and returns how many are
// queued afterwards. Enqueueing is idempotent per kind and key: a queued
// job only moves forward (lower priority, earlier due time, but a pending
// retry keeps its time); a done one is queued again from scratch with the
// new payload; a running one is left alone, unless the job asks for a
// rerun (NewJob.RequeueIfRunning): then it runs once more at once after
// this run, whether the run ends done (FinishJob) or with a retry
// (RetryJob); a failed one is left alone too, unless retryFailed.
// The pools listening are woken at commit, once per kind.
func (s *Store) EnqueueJobs(ctx context.Context, jobs []NewJob, retryFailed bool) (int, error) {
	var n int
	err := s.inTx(ctx, func(q *db.Queries) error {
		var err error
		n, err = enqueueJobs(ctx, q, jobs, retryFailed)
		return err
	})
	return n, err
}

// enqueueJobs is EnqueueJobs in the caller's transaction q, so that a job
// is queued together with what caused it.
func enqueueJobs(ctx context.Context, q *db.Queries, jobs []NewJob, retryFailed bool) (int, error) {
	n := 0
	var kinds []string
	for i := range jobs {
		p, err := jobs[i].params(retryFailed)
		if err != nil {
			return 0, err
		}
		r, err := q.EnqueueJob(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		} else if err != nil {
			return 0, fmt.Errorf("enqueue %s job: %w", p.Kind, err)
		}
		if r.State != JobQueued {
			continue // a running job asked to run again: FinishJob or RetryJob wakes the pools
		}
		n++
		if !slices.Contains(kinds, p.Kind) {
			kinds = append(kinds, p.Kind)
		}
	}
	for _, k := range kinds {
		if err := q.NotifyJobs(ctx, k); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// ClaimedJob is a job a pool holds a lease on.
type ClaimedJob struct {
	ID            int64
	Kind          string
	Key           string
	MessageSHA256 string
	// StoreID is the message store of MessageSHA256.
	StoreID  int64
	Priority int
	Payload  json.RawMessage
	// Attempt is this claim's number since the job was enqueued, from 1;
	// a release and a rerun asked for during a failed run take their
	// attempt back (ReleaseJob, RetryJob), and a rerun after a done run
	// starts again from 1 (FinishJob).
	Attempt     int
	MaxAttempts int
	Lease       []byte
}

// ClaimJobs leases up to limit due jobs of kinds for leaseFor, in priority
// order, and counts the attempt. Jobs another pool holds are skipped.
func (s *Store) ClaimJobs(ctx context.Context, kinds []string, lease []byte, leaseFor time.Duration, limit int) ([]ClaimedJob, error) {
	if len(kinds) == 0 || limit < 1 {
		return nil, nil
	}
	rows, err := s.q.ClaimJobs(ctx, db.ClaimJobsParams{Lease: lease, LeaseSeconds: leaseFor.Seconds(), Kinds: kinds, MaxRows: clampInt32(limit)})
	if err != nil {
		return nil, err
	}
	// RETURNING has no order: the claim's order, so that a pool starts
	// the most urgent job first.
	slices.SortFunc(rows, func(a, b db.ClaimJobsRow) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), a.RunAfter.Compare(b.RunAfter), cmp.Compare(a.ID, b.ID))
	})
	out := make([]ClaimedJob, 0, len(rows))
	for _, r := range rows {
		out = append(out, ClaimedJob{
			ID: r.ID, Kind: r.Kind, Key: r.Key, MessageSHA256: deref(r.MessageSha256), StoreID: r.StoreID, Priority: int(r.Priority),
			Payload: r.Payload, Attempt: int(r.Attempts), MaxAttempts: int(r.MaxAttempts), Lease: lease,
		})
	}
	return out, nil
}

// ExtendJobLeases extends the leases of the jobs (ids[i] with leases[i])
// by leaseFor and returns, per job ID, the lease that is still held. A job
// whose lease is missing from the result lost it.
func (s *Store) ExtendJobLeases(ctx context.Context, ids []int64, leases [][]byte, leaseFor time.Duration) (map[int64][]byte, error) {
	held := make(map[int64][]byte, len(ids))
	if len(ids) == 0 {
		return held, nil
	}
	rows, err := s.q.ExtendJobLeases(ctx, db.ExtendJobLeasesParams{LeaseSeconds: leaseFor.Seconds(), Ids: ids, Leases: leases})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		held[r.ID] = r.LeaseToken
	}
	return held, nil
}

// FinishJob marks a job done, or queues it again at once as a fresh job
// (attempts 0) when a rerun was asked for during the run
// (NewJob.RequeueIfRunning) and wakes the pools listening. It returns
// ErrNotFound if the lease was lost.
func (s *Store) FinishJob(ctx context.Context, id int64, lease []byte) error {
	return s.FinishJobWithCode(ctx, id, lease, "")
}

// FinishJobWithCode is FinishJob that keeps code (never message content)
// in last_error of the done job, such as "recipient_gone"; empty keeps
// none.
func (s *Store) FinishJobWithCode(ctx context.Context, id int64, lease []byte, code string) error {
	p := db.FinishJobParams{ID: id, Lease: lease}
	if code != "" {
		p.Code = &code
	}
	r, err := s.q.FinishJob(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || r.State != JobQueued {
		return err
	}
	// The row is queued already, and the calling pool looks for work once
	// the slot is free; a lost notification only delays other pools until
	// their next poll.
	_ = s.q.NotifyJobs(ctx, r.Kind)
	return nil
}

// JobBackoff is the retry delay of a kind: first after the first attempt,
// doubled per attempt up to limit, and from half of that to all of it
// (equal jitter).
type JobBackoff struct {
	First, Cap time.Duration
}

// RetryJob records a failed attempt with code (never message content):
// the job fails if it used its attempts or permanent is set, else it is
// queued again after the backoff. A rerun asked for during the run
// (NewJob.RequeueIfRunning) queues it again at once instead, takes the
// failed attempt back and wakes the pools listening (#116); a permanent
// error or used-up attempts still fail the job. A handler must never
// request a rerun of its own job, or a job failing on every run would
// never reach failed. It returns the new state and due time, or
// ErrNotFound if the lease was lost.
func (s *Store) RetryJob(ctx context.Context, id int64, lease []byte, code string, permanent bool, b JobBackoff) (string, time.Time, error) {
	r, err := s.q.RetryJob(ctx, db.RetryJobParams{
		ID: id, Lease: lease, Code: code, Permanent: permanent, FirstSeconds: b.First.Seconds(), CapSeconds: b.Cap.Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if r.Due && r.State == JobQueued {
		// As in FinishJobWithCode: the row is queued already, and a lost
		// notification only delays other pools until their next poll.
		_ = s.q.NotifyJobs(ctx, r.Kind)
	}
	return r.State, r.RunAfter, nil
}

// ReapedJob is a job whose lease expired.
type ReapedJob struct {
	ID       int64
	Kind     string
	Key      string
	State    string // queued again, or failed
	Attempts int
}

// ReapExpiredJobs retries up to limit running jobs of kind whose lease
// expired, as after an error with code "lease expired": the attempt of
// the process that held it counts. Leases in own (the caller's) are left
// alone: the caller's heartbeat decides about them.
func (s *Store) ReapExpiredJobs(ctx context.Context, kind string, b JobBackoff, own [][]byte, limit int) ([]ReapedJob, error) {
	if own == nil {
		own = [][]byte{}
	}
	rows, err := s.q.ReapExpiredJobs(ctx, db.ReapExpiredJobsParams{
		Kind: kind, FirstSeconds: b.First.Seconds(), CapSeconds: b.Cap.Seconds(), Own: own, MaxRows: clampInt32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]ReapedJob, 0, len(rows))
	for _, r := range rows {
		out = append(out, ReapedJob{ID: r.ID, Kind: r.Kind, Key: r.Key, State: r.State, Attempts: int(r.Attempts)})
	}
	return out, nil
}

// ReleaseJob queues a job again at once without counting the attempt, at
// shutdown. It returns ErrNotFound if the lease was lost.
func (s *Store) ReleaseJob(ctx context.Context, id int64, lease []byte) error {
	return one(s.q.ReleaseJob(ctx, db.ReleaseJobParams{ID: id, Lease: lease}))
}

// ContinueJob queues a job again at once with a new payload (a cursor)
// and its attempts reset, for a handler that did part of its work. It
// returns ErrNotFound if the lease was lost.
func (s *Store) ContinueJob(ctx context.Context, id int64, lease []byte, payload json.RawMessage) error {
	if payload == nil {
		payload = []byte("{}")
	}
	if len(payload) > MaxJobPayload {
		return fmt.Errorf("job payload over %d bytes", MaxJobPayload)
	}
	return one(s.q.ContinueJob(ctx, db.ContinueJobParams{ID: id, Lease: lease, Payload: payload}))
}

// NextJobDue returns how long until the next queued job of kinds is due,
// or the next lease of leaseKinds not in own expires (zero or less if that
// has passed), measured on the database's clock. ok is false when there is
// neither. A pool passes its claim kinds as kinds and adds the kinds it
// only reaps to leaseKinds.
func (s *Store) NextJobDue(ctx context.Context, kinds, leaseKinds []string, own [][]byte) (wait time.Duration, ok bool, err error) {
	if len(kinds) == 0 && len(leaseKinds) == 0 {
		return 0, false, nil
	}
	if kinds == nil {
		kinds = []string{}
	}
	if leaseKinds == nil {
		leaseKinds = []string{}
	}
	if own == nil {
		own = [][]byte{}
	}
	secs, err := s.q.NextJobDue(ctx, db.NextJobDueParams{Kinds: kinds, LeaseKinds: leaseKinds, Own: own})
	if err != nil || math.IsInf(secs, 1) {
		return 0, false, err
	}
	if secs > (100 * 365 * 24 * time.Hour).Seconds() {
		secs = (100 * 365 * 24 * time.Hour).Seconds()
	}
	return time.Duration(secs * float64(time.Second)), true, nil
}

// DeleteDoneJobs removes done jobs that finished more than keep ago and
// returns how many.
func (s *Store) DeleteDoneJobs(ctx context.Context, keep time.Duration) (int, error) {
	total := 0
	for {
		n, err := s.q.DeleteDoneJobs(ctx, keep.Seconds())
		total += int(n)
		if err != nil || n < 1000 {
			return total, err
		}
	}
}

// JobStat is the queue of one kind with work that is not done.
type JobStat struct {
	Kind string
	// Queued counts the queued jobs without a pending retry: due, or
	// enqueued for later.
	Queued int64
	// Retrying counts the queued jobs that wait for a retry.
	Retrying int64
	Running  int64
	Failed   int64
	// OldestDue is how long the oldest due job has been due; OldestNew the
	// same for jobs of new mail (PriorityNew). Zero when there is none.
	OldestDue time.Duration
	OldestNew time.Duration
}

// JobStats returns the queue per kind, by kind name.
func (s *Store) JobStats(ctx context.Context) ([]JobStat, error) {
	rows, err := s.q.JobStats(ctx, PriorityNew)
	if err != nil {
		return nil, err
	}
	out := make([]JobStat, 0, len(rows))
	for _, r := range rows {
		out = append(out, JobStat{
			Kind: r.Kind, Queued: r.Queued, Retrying: r.Retrying, Running: r.Running, Failed: r.Failed,
			OldestDue: secondsDuration(r.OldestDueSeconds), OldestNew: secondsDuration(r.OldestNewSeconds),
		})
	}
	return out, nil
}

func secondsDuration(s float64) time.Duration {
	if s <= 0 {
		return 0
	}
	return time.Duration(s * float64(time.Second))
}

// RetryFailedJobs queues the failed jobs of kind again from scratch and
// returns how many, together with the audit entry of ctx (with the
// number in "jobs"); the pools
// listening are woken at commit.
func (s *Store) RetryFailedJobs(ctx context.Context, kind string) (int, error) {
	if !ValidJobKind(kind) {
		return 0, fmt.Errorf("job kind %q is not valid", kind)
	}
	var n int64
	err := s.inTx(ctx, func(q *db.Queries) error {
		var err error
		if n, err = q.RetryFailedJobs(ctx, kind); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil {
			e.Detail("jobs", n)
		}
		if n == 0 {
			return nil
		}
		return q.NotifyJobs(ctx, kind)
	})
	return int(n), err
}

// RequeueTooLongJobs queues again from scratch the jobs of any kind that
// failed or wait for a retry because a text was too long for the search index
// ("db 54000"), and returns their kinds. Before 1.16.1 such a job failed each
// time; the texts are shortened now (fitText, maxTokens). The payload, a
// job's cursor, stays.
func (s *Store) RequeueTooLongJobs(ctx context.Context) ([]string, error) {
	var kinds []string
	err := s.inTx(ctx, func(q *db.Queries) error {
		var err error
		if kinds, err = q.RequeueTooLongJobs(ctx); err != nil {
			return err
		}
		slices.Sort(kinds)
		for _, k := range slices.Compact(slices.Clone(kinds)) {
			if err := q.NotifyJobs(ctx, k); err != nil {
				return err
			}
		}
		return nil
	})
	return kinds, err
}

// JobListener receives the notifications of EnqueueJobs on a connection
// of its own, outside the pool.
type JobListener struct {
	conn *pgx.Conn
}

// ListenJobs opens a connection with the store's settings (application_name
// JobListenerApp) and listens on JobsChannel.
func (s *Store) ListenJobs(ctx context.Context) (*JobListener, error) {
	cfg := s.pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = JobListenerApp
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+JobsChannel); err != nil {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return &JobListener{conn: conn}, nil
}

// Wait returns the kind of the next notification.
func (l *JobListener) Wait(ctx context.Context) (string, error) {
	n, err := l.conn.WaitForNotification(ctx)
	if err != nil {
		return "", err
	}
	return n.Payload, nil
}

// Close closes the connection.
func (l *JobListener) Close(ctx context.Context) error { return l.conn.Close(ctx) }

// SQLState returns the SQLSTATE of a PostgreSQL error in err's chain.
func SQLState(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, true
	}
	return "", false
}
