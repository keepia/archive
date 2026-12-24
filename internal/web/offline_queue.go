package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// The bulk fetches of offline copies (pklnx/archivum#245, part 4) take
// turns, so that the first sync of a large archive leaves the processor,
// the memory and the database connections to the web UI and the intake.
const (
	// offlineSlots answers are made and sent at the same time. With two,
	// devices copied no faster on 2 cores, and the intake over SMTP fell by
	// 40 % instead of 24 % (medians; the runs with two had more other load
	// on the computer). For an IMAP sync the runs showed no clear
	// difference: 39 % with two, 22 to 40 % with one.
	offlineSlots = 1
	// offlineWaiting more users wait for one, in order of arrival.
	offlineWaiting = 8
	// offlineHold is how long an answer may hold its slot.
	offlineHold = 30 * time.Second
	// offlineWait is how long a request waits for a slot: two answers. A
	// slot is free at its deadline, also when the answer returns later or
	// never, so the first two in the queue get a turn, and two users who
	// use up their slots cannot keep out a third.
	offlineWait = 2 * offlineHold
	// offlineRetry is the Retry-After of a request that gets no turn.
	offlineRetry = 5 * time.Second
)

var (
	errOfflineBusy = errors.New("another fetch of this user's offline copies is running; ask for one at a time")
	errOfflineFull = errors.New("too many devices are fetching an offline copy; try again later")
)

// offlineQueue hands out the slots. A user has one request in it, waiting
// or holding, whatever number of devices they have.
type offlineQueue struct {
	mu      sync.Mutex
	users   map[int64]bool
	holding []*offlineSlot
	waiting []*offlineSlot
}

// offlineSlot is one request's place in the queue. until and end are set
// before ready is closed.
type offlineSlot struct {
	user  int64
	ready chan struct{}
	until time.Time
	end   *time.Timer // takes the slot back at until
}

func newOfflineQueue() *offlineQueue { return &offlineQueue{users: map[int64]bool{}} }

// enter waits for a slot. The caller gives it back with leave. An error is
// errOfflineBusy, errOfflineFull or that of ctx.
func (q *offlineQueue) enter(ctx context.Context, user int64) (*offlineSlot, error) {
	t := &offlineSlot{user: user, ready: make(chan struct{})}
	q.mu.Lock()
	if q.users[user] {
		q.mu.Unlock()
		return nil, errOfflineBusy
	}
	if len(q.holding) >= offlineSlots && len(q.waiting) >= offlineWaiting {
		q.mu.Unlock()
		return nil, errOfflineFull
	}
	q.users[user] = true
	q.waiting = append(q.waiting, t)
	q.grant()
	q.mu.Unlock()

	timeout := time.NewTimer(offlineWait)
	defer timeout.Stop()
	select {
	case <-t.ready:
		return t, nil
	case <-ctx.Done():
		q.leave(t)
		return nil, ctx.Err()
	case <-timeout.C:
	}
	q.expire() // a slot that ends at this moment
	select {
	case <-t.ready:
		return t, nil
	default:
		q.leave(t)
		return nil, errOfflineFull
	}
}

// expire takes back the slots past their deadline, also where the answer has
// not returned yet: its user stays in q.users until it does.
func (q *offlineQueue) expire() {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	q.holding = slices.DeleteFunc(q.holding, func(h *offlineSlot) bool { return !now.Before(h.until) })
	q.grant()
}

// leave gives a slot back, or the place in the queue, and hands a free slot
// to the first in the queue at once: one that asks again comes after it.
func (q *offlineQueue) leave(t *offlineSlot) {
	q.mu.Lock()
	defer q.mu.Unlock()
	is := func(o *offlineSlot) bool { return o == t }
	q.holding, q.waiting = slices.DeleteFunc(q.holding, is), slices.DeleteFunc(q.waiting, is)
	delete(q.users, t.user)
	if t.end != nil {
		t.end.Stop()
	}
	q.grant()
}

// grant gives the free slots to the first in the queue. Called with mu held.
func (q *offlineQueue) grant() {
	for len(q.holding) < offlineSlots && len(q.waiting) > 0 {
		t := q.waiting[0]
		q.waiting = slices.Delete(q.waiting, 0, 1)
		t.until = time.Now().Add(offlineHold)
		t.end = time.AfterFunc(offlineHold, q.expire)
		q.holding = append(q.holding, t)
		close(t.ready)
	}
}

// offlineTurn runs answer when the request has a slot, and answers 429 if
// it gets none. The slot's end is the deadline of answer's context and of
// everything written to the client: then the connection is cut and the
// slot is free, however slowly the client reads.
func (s *Server) offlineTurn(w http.ResponseWriter, r *http.Request, answer func(ctx context.Context)) {
	t, err := s.offlineQueue.enter(r.Context(), userID(r))
	switch {
	case errors.Is(err, errOfflineBusy), errors.Is(err, errOfflineFull):
		secs := int(offlineRetry / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.writeJSON(w, http.StatusTooManyRequests, retryJSON{Error: err.Error(), RetryAfter: secs})
		return
	case err != nil:
		panic(http.ErrAbortHandler) // the client is gone
	}
	defer s.offlineQueue.leave(t)
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(t.until); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), t.until)
	defer cancel()
	answer(ctx)
	// Sent while the slot is held. An answer that was not sent whole ends
	// with its connection, never as if it were complete.
	if err := rc.Flush(); err != nil || ctx.Err() != nil {
		s.log.Debug("offline fetch cut off", "path", r.URL.Path, "err", errors.Join(err, ctx.Err()))
		panic(http.ErrAbortHandler)
	}
}
