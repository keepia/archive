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
	// offlineSlots answers are made and sent at the same time.
	offlineSlots = 2
	// offlineWaiting more users wait for one, in order of arrival.
	offlineWaiting = 8
	// offlineHold is how long an answer may hold its slot, and how long a
	// request waits for one. They are the same so that the first two in the
	// queue always get a turn: whoever holds the slots has lost them by
	// then. A shorter wait would let two busy users keep out a third.
	offlineHold = 60 * time.Second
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

// offlineSlot is one request's place in the queue. until is set before
// ready is closed.
type offlineSlot struct {
	user  int64
	ready chan struct{}
	until time.Time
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

	timeout := time.NewTimer(offlineHold)
	defer timeout.Stop()
	select {
	case <-t.ready:
		return t, nil
	case <-ctx.Done():
		q.leave(t)
		return nil, ctx.Err()
	case <-timeout.C:
	}
	// The slots held when this request came are past their deadline now,
	// also where the answer has not returned yet.
	q.mu.Lock()
	now := time.Now()
	q.holding = slices.DeleteFunc(q.holding, func(h *offlineSlot) bool { return !now.Before(h.until) })
	q.grant()
	q.mu.Unlock()
	select {
	case <-t.ready:
		return t, nil
	default:
		q.leave(t)
		return nil, errOfflineFull
	}
}

// leave gives a slot back, or the place in the queue, and hands a free slot
// to the first in the queue at once: one that asks again comes after it.
func (q *offlineQueue) leave(t *offlineSlot) {
	q.mu.Lock()
	defer q.mu.Unlock()
	is := func(o *offlineSlot) bool { return o == t }
	q.holding, q.waiting = slices.DeleteFunc(q.holding, is), slices.DeleteFunc(q.waiting, is)
	delete(q.users, t.user)
	q.grant()
}

// grant gives the free slots to the first in the queue. Called with mu held.
func (q *offlineQueue) grant() {
	for len(q.holding) < offlineSlots && len(q.waiting) > 0 {
		t := q.waiting[0]
		q.waiting = slices.Delete(q.waiting, 0, 1)
		t.until = time.Now().Add(offlineHold)
		q.holding = append(q.holding, t)
		close(t.ready)
	}
}

// offlineTurn runs answer when the request has a slot, and answers 429 if
// it gets none. The slot's end is the deadline of answer's context and of
// everything written to the client: then the connection is cut and the
// slot is free, however slowly the client reads.
func (s *Server) offlineTurn(w http.ResponseWriter, r *http.Request, answer func(ctx context.Context)) {
	rc := http.NewResponseController(w)
	// The body is read. The server's ReadTimeout runs on and would end the
	// request's context while it waits; from here the turn bounds it.
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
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
