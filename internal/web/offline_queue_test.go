package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pklnx/archivum/internal/store"
)

// The turns of the bulk fetches (#245, part 4), on the clock of
// testing/synctest: the real server with its timeouts, over connections in
// memory, with an answer the test controls. Nothing here waits for time.

type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	if c, ok := <-l; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}
func (l pipeListener) Close() error { close(l); return nil } // called once, by the server
func (pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

// turnServer answers a request of the user in X-User through offlineTurn.
type turnServer struct {
	t       *testing.T
	client  *http.Client
	started chan int64                       // the users whose answer began, in order
	release map[int64]chan struct{}          // ends a user's answer
	answer  func(http.ResponseWriter, int64) // instead of waiting for release
	late    time.Duration                    // how long after its deadline an answer returns
	running atomic.Int64                     // requests in the server
}

func newTurnServer(t *testing.T) *turnServer {
	ts := &turnServer{t: t, started: make(chan int64, 100), release: map[int64]chan struct{}{}}
	for u := range int64(20) {
		ts.release[u] = make(chan struct{})
	}
	s := &Server{log: slog.New(slog.DiscardHandler), offlineQueue: newOfflineQueue()}
	ln := make(pipeListener)
	srv := newHTTPServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.running.Add(1)
		defer ts.running.Add(-1)
		user, _ := strconv.ParseInt(r.Header.Get("X-User"), 10, 64)
		_, _ = io.Copy(io.Discard, r.Body)
		r = r.WithContext(context.WithValue(r.Context(), sessionKey{}, &store.Session{UserID: user}))
		s.offlineTurn(w, r, func(ctx context.Context) {
			ts.started <- user
			if ts.answer != nil {
				ts.answer(w, user)
				return
			}
			select {
			case <-ts.release[user]:
				_, _ = io.WriteString(w, "done")
			case <-ctx.Done():
				time.Sleep(ts.late)
			}
		})
	}))
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(ln) }()
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		a, b := net.Pipe()
		select {
		case ln <- b:
			return a, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	ts.client = &http.Client{Transport: transport}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		_ = srv.Close()
		<-done
	})
	return ts
}

type turnResult struct {
	user   int64
	status int
	retry  string
	body   string
	err    error
	after  time.Duration
}

// ask sends a request and returns when it holds a slot, waits or is
// answered.
func (ts *turnServer) ask(ctx context.Context, user int64) <-chan turnResult {
	out := make(chan turnResult, 1)
	begin := time.Now()
	go func() {
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://archive/", strings.NewReader(`{"text":[1]}`))
		req.Header.Set("X-User", strconv.FormatInt(user, 10))
		resp, err := ts.client.Do(req)
		res := turnResult{user: user, err: err}
		if err == nil {
			var b []byte
			b, res.err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			res.status, res.retry, res.body = resp.StatusCode, resp.Header.Get("Retry-After"), string(b)
		}
		res.after = time.Since(begin)
		out <- res
	}()
	synctest.Wait()
	return out
}

func (ts *turnServer) order(want ...int64) {
	ts.t.Helper()
	synctest.Wait()
	got := []int64{}
	for len(ts.started) > 0 {
		got = append(got, <-ts.started)
	}
	if !slices.Equal(got, want) {
		ts.t.Fatalf("the answers of users %v began, want %v", got, want)
	}
}

func (ts *turnServer) refused(what string, c <-chan turnResult, want error) {
	ts.t.Helper()
	select {
	case r := <-c:
		if r.status != 429 || r.retry != "5" || strings.TrimSpace(r.body) != fmt.Sprintf(`{"error":%q,"retryAfter":5}`, want) {
			ts.t.Fatalf("%s: %+v", what, r)
		}
	default:
		ts.t.Fatalf("%s: no answer", what)
	}
}

// TestOfflineQueueOrder: one answer at a time, one request per user,
// eight more users in order of arrival, everyone else 429, and a request
// whose client is gone leaves the queue. Counter-proofs: take the last of
// the queue in grant; drop the check of q.users; drop the limit of the
// queue; leave a gone request in it.
func TestOfflineQueueOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ts := newTurnServer(t)
		ctx := t.Context()
		answers := map[int64]<-chan turnResult{}
		gone, leave := context.WithCancel(ctx)
		for u := int64(1); u <= 9; u++ {
			c := ctx
			if u == 3 {
				c = gone
			}
			answers[u] = ts.ask(c, u)
		}
		ts.order(1)
		ts.refused("a tenth user", ts.ask(ctx, 10), errOfflineFull)
		ts.refused("a second request beside a running one", ts.ask(ctx, 1), errOfflineBusy)
		ts.refused("a second request beside a waiting one", ts.ask(ctx, 5), errOfflineBusy)

		close(ts.release[1])
		ts.order(2)
		if r := <-answers[1]; r.err != nil || r.body != "done" {
			t.Fatalf("user 1: %+v", r)
		}
		// Asking again, user 1 comes last.
		ts.release[1] = make(chan struct{})
		again := ts.ask(ctx, 1)
		ts.refused("the queue is full again", ts.ask(ctx, 10), errOfflineFull)
		leave()
		synctest.Wait()
		tenth := ts.ask(ctx, 10)
		for _, step := range []struct{ ends, starts int64 }{{2, 4}, {4, 5}, {5, 6}, {6, 7}, {7, 8}, {8, 9}, {9, 1}, {1, 10}} {
			close(ts.release[step.ends])
			ts.order(step.starts)
		}
		close(ts.release[10])
		for _, c := range []<-chan turnResult{again, tenth} {
			if r := <-c; r.err != nil || r.body != "done" {
				t.Fatalf("%+v", r)
			}
		}
		if r := <-answers[3]; r.err == nil {
			t.Fatalf("the request that left was answered: %+v", r)
		}
	})
}

// TestOfflineQueueDeadline: a client that does not read its answer loses
// the slot after 30 seconds, with its connection cut, and the first in the
// queue gets it, although the holder asks again at once and another waits.
// No request is left in the server then. Counter-proofs: a wait shorter
// than the deadline; no deadline for the writes; give the slot to whoever asks first instead of
// the queue.
func TestOfflineQueueDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ts := newTurnServer(t)
		ctx := t.Context()
		page := bytes.Repeat([]byte("x"), 1<<20)
		ts.answer = func(w http.ResponseWriter, user int64) {
			if user == 1 {
				_, _ = w.Write(page)
				return
			}
			_, _ = io.WriteString(w, "done")
		}
		// The holder reads the first bytes only.
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://archive/", strings.NewReader("{}"))
		req.Header.Set("X-User", "1")
		held, err := ts.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		ts.order(1)
		second := ts.ask(ctx, 2)
		time.Sleep(time.Nanosecond)
		third := ts.ask(ctx, 3)
		time.Sleep(offlineHold - 2*time.Nanosecond)
		ts.order()
		time.Sleep(time.Nanosecond)
		again := ts.ask(ctx, 1)
		synctest.Wait()
		if len(ts.started) < 2 {
			t.Fatalf("%d answers after the deadline, want those of the queue", len(ts.started))
		}
		if first, next := <-ts.started, <-ts.started; first != 2 || next != 3 {
			t.Fatalf("the slot went to users %d and %d, want 2 and 3", first, next)
		}
		if r := <-second; r.status != 200 || r.body != "done" || r.after != offlineHold {
			t.Fatalf("first in the queue: %+v", r)
		}
		if r := <-third; r.status != 200 || r.body != "done" || r.after >= offlineHold {
			t.Fatalf("second in the queue: %+v", r)
		}
		if n := ts.running.Load(); n != 0 {
			t.Fatalf("%d requests still in the server", n)
		}
		if n, err := io.Copy(io.Discard, held.Body); err == nil {
			t.Fatalf("%d bytes and a complete answer after the deadline", n)
		}
		_ = held.Body.Close()
		if r := <-again; r.status != 200 && r.status != 429 {
			t.Fatalf("asked again: %+v", r)
		}
	})
}

// TestOfflineQueueThird: two users whose answers take the whole slot, and
// who ask again at once, do not keep out a third: it gets its turn within
// its wait, without a 429, also when their answers return only after their
// deadline. Counter-proofs: 60 seconds for an answer with the same wait; no
// timer that takes a slot back at its deadline.
func TestOfflineQueueThird(t *testing.T) {
	if offlineSlots != 1 || offlineHold != 30*time.Second || offlineWait != time.Minute {
		t.Error("the turns are not those of docs/reference/api.md")
	}
	for _, c := range []struct{ comes, late time.Duration }{
		{time.Nanosecond, 0}, {10 * time.Second, 0}, {29 * time.Second, 0}, {time.Nanosecond, time.Millisecond}, {time.Nanosecond, 5 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			ts := newTurnServer(t)
			ts.late = c.late
			ctx := t.Context()
			close(ts.release[3]) // its answer is sent at once, those of 1 and 2 never end
			one := ts.ask(ctx, 1)
			time.Sleep(time.Nanosecond)
			two := ts.ask(ctx, 2)
			time.Sleep(c.comes)
			third := ts.ask(ctx, 3)
			for _, c := range []*<-chan turnResult{&one, &two} {
				r := <-*c
				if r.err == nil {
					t.Fatalf("user %d: a complete answer: %+v", r.user, r)
				}
				*c = ts.ask(ctx, r.user)
			}
			if r := <-third; r.status != 200 || r.body != "done" || r.after > offlineWait {
				t.Fatalf("coming after %v, answers late by %v: %+v", c.comes, c.late, r)
			}
			ts.order(1, 2, 3, 1)
			for _, c := range []<-chan turnResult{one, two} {
				<-c
			}
		})
	}
}

// TestOfflineQueueStuck: an answer that does not even return at its
// deadline, as with a hanging disk, does not keep the slot from the queue:
// the first two in it get a turn, the third 429 after 60 seconds.
// Counter-proof: do not take back the slots past their deadline.
func TestOfflineQueueStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newOfflineQueue()
		enter := func(user int64) <-chan error {
			out := make(chan error, 1)
			go func() { _, err := q.enter(t.Context(), user); out <- err }()
			synctest.Wait()
			return out
		}
		<-enter(1)
		// Nobody returns, and all three came just after user 1.
		time.Sleep(time.Nanosecond)
		begin := time.Now()
		second, third, fourth := enter(2), enter(3), enter(4)
		if err := <-second; err != nil || time.Since(begin) != offlineHold-time.Nanosecond {
			t.Fatalf("user 2 after %v: %v", time.Since(begin), err)
		}
		if err := <-third; err != nil || time.Since(begin) != offlineWait-time.Nanosecond {
			t.Fatalf("user 3 after %v: %v", time.Since(begin), err)
		}
		if err := <-fourth; !errors.Is(err, errOfflineFull) || time.Since(begin) != offlineWait {
			t.Fatalf("user 4 after %v: %v", time.Since(begin), err)
		}
		synctest.Wait()
		if !q.users[1] || q.users[4] || len(q.waiting) != 0 || len(q.holding) != 1 {
			t.Fatalf("left behind: %v, %d waiting, %d holding", q.users, len(q.waiting), len(q.holding))
		}
	})
}
