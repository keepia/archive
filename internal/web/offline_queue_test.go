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

// TestOfflineQueueOrder: two answers at a time, one request per user,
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
		for u := int64(1); u <= 10; u++ {
			c := ctx
			if u == 4 {
				c = gone
			}
			answers[u] = ts.ask(c, u)
		}
		ts.order(1, 2)
		ts.refused("an eleventh user", ts.ask(ctx, 11), errOfflineFull)
		ts.refused("a second request beside a running one", ts.ask(ctx, 1), errOfflineBusy)
		ts.refused("a second request beside a waiting one", ts.ask(ctx, 5), errOfflineBusy)

		close(ts.release[2])
		ts.order(3)
		if r := <-answers[2]; r.err != nil || r.body != "done" {
			t.Fatalf("user 2: %+v", r)
		}
		// Asking again, user 2 comes last.
		ts.release[2] = make(chan struct{})
		again := ts.ask(ctx, 2)
		ts.refused("the queue is full again", ts.ask(ctx, 11), errOfflineFull)
		leave()
		synctest.Wait()
		eleventh := ts.ask(ctx, 11)
		for _, step := range []struct{ ends, starts int64 }{{1, 5}, {3, 6}, {5, 7}, {6, 8}, {7, 9}, {8, 10}, {9, 2}, {10, 11}} {
			close(ts.release[step.ends])
			ts.order(step.starts)
		}
		close(ts.release[2])
		close(ts.release[11])
		for _, c := range []<-chan turnResult{again, eleventh} {
			if r := <-c; r.err != nil || r.body != "done" {
				t.Fatalf("%+v", r)
			}
		}
		if r := <-answers[4]; r.err == nil {
			t.Fatalf("the request that left was answered: %+v", r)
		}
	})
}

// TestOfflineQueueDeadline: two clients that do not read their answer lose
// the slot after 60 seconds, with their connection cut, and the first two
// in the queue get it, although both holders ask again at once; a third
// waits no longer than 60 seconds itself. No request is left in the
// server then. Counter-proofs: a wait shorter than the deadline; no
// deadline for the writes; give the slot to whoever asks first instead of
// the queue.
func TestOfflineQueueDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ts := newTurnServer(t)
		ctx := t.Context()
		page := bytes.Repeat([]byte("x"), 1<<20)
		ts.answer = func(w http.ResponseWriter, user int64) {
			if user <= 2 {
				_, _ = w.Write(page)
				return
			}
			_, _ = io.WriteString(w, "done")
		}
		// The holders read the first bytes only.
		type held struct {
			resp *http.Response
			err  error
		}
		stuck := func(user int64) held {
			req, _ := http.NewRequestWithContext(ctx, "POST", "http://archive/", strings.NewReader("{}"))
			req.Header.Set("X-User", strconv.FormatInt(user, 10))
			resp, err := ts.client.Do(req)
			return held{resp, err}
		}
		one, two := stuck(1), stuck(2)
		if one.err != nil || two.err != nil {
			t.Fatal(one.err, two.err)
		}
		ts.order(1, 2)
		// At the same moment as the holders, so their wait ends with the
		// holders' deadline.
		third, fourth := ts.ask(ctx, 3), ts.ask(ctx, 4)
		time.Sleep(offlineHold - time.Nanosecond)
		ts.order()
		time.Sleep(time.Nanosecond)
		againOne, againTwo := ts.ask(ctx, 1), ts.ask(ctx, 2)
		synctest.Wait()
		got := []int64{}
		for len(ts.started) > 0 {
			got = append(got, <-ts.started)
		}
		if len(got) < 2 || got[0]+got[1] != 7 {
			t.Fatalf("the slots went to users %v, want 3 and 4 first", got)
		}
		for _, c := range []<-chan turnResult{third, fourth} {
			if r := <-c; r.status != 200 || r.body != "done" || r.after != offlineHold {
				t.Fatalf("in the queue: %+v", r)
			}
		}
		if n := ts.running.Load(); n != 0 {
			t.Fatalf("%d requests still in the server", n)
		}
		for i, h := range []held{one, two} {
			if n, err := io.Copy(io.Discard, h.resp.Body); err == nil {
				t.Fatalf("user %d: %d bytes and a complete answer after the deadline", i+1, n)
			}
			_ = h.resp.Body.Close()
		}
		for _, c := range []<-chan turnResult{againOne, againTwo} {
			if r := <-c; r.status != 200 && r.status != 429 {
				t.Fatalf("asked again: %+v", r)
			}
		}
	})
}

// TestOfflineQueueStuck: an answer that does not even return at its
// deadline, as with a hanging disk, does not keep the slot from the queue;
// without a free slot the wait ends after 60 seconds with 429.
// Counter-proof: do not take the slots past their deadline back in enter.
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
		time.Sleep(time.Second)
		<-enter(2)
		third, fourth := enter(3), enter(4)
		time.Sleep(offlineHold)
		synctest.Wait()
		// Both slots are past their deadline when the wait ends; nobody
		// returned.
		if err := <-third; err != nil {
			t.Fatalf("user 3: %v", err)
		}
		if err := <-fourth; err != nil {
			t.Fatalf("user 4: %v", err)
		}
		begin := time.Now()
		fifth, sixth, seventh := enter(5), enter(6), enter(7)
		errs := []error{<-fifth, <-sixth, <-seventh}
		if errs[0] != nil || errs[1] != nil || !errors.Is(errs[2], errOfflineFull) || time.Since(begin) != offlineHold {
			t.Fatalf("users 5 to 7 after %v: %v", time.Since(begin), errs)
		}
		if q.users[7] || len(q.waiting) != 0 || len(q.holding) != 2 {
			t.Fatalf("left behind: %v, %d waiting, %d holding", q.users, len(q.waiting), len(q.holding))
		}
	})
}
