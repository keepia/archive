package imaptest

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/keepia/archive/internal/testwait"
)

// heldConn is a TCP conn whose SetReadDeadline can be held: after hold,
// the next call signals entered and returns only at release. It records
// the last deadline set.
type heldConn struct {
	net.Conn
	entered chan struct{}
	release chan struct{}

	mu   sync.Mutex
	held bool
	last time.Time
}

func newHeldConn() *heldConn {
	return &heldConn{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

// hold makes the next SetReadDeadline wait for release.
func (c *heldConn) hold() {
	c.mu.Lock()
	c.held = true
	c.mu.Unlock()
}

func (c *heldConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.last = t
	held := c.held
	c.held = false
	c.mu.Unlock()
	if held {
		c.entered <- struct{}{}
		<-c.release
	}
	return nil
}

func (c *heldConn) lastDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// wait returns once ch is ready, or fails the test with what after
// testwait.Limit.
func wait[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	timer := time.NewTimer(testwait.Limit(t))
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("no %s", what)
	}
}

// TestSpyNotifiesAfterDeadline: SetReadDeadline passes the deadline to the
// TCP conn while holding the spy's lock and notifies Changed only after
// that, so a waiter woken by Changed finds the deadline applied and its
// Expire cannot be undone by the pending call (keepia/archive#74).
func TestSpyNotifiesAfterDeadline(t *testing.T) {
	tcp := newHeldConn()
	s := &ConnSpy{Conn: tcp}
	changed := s.Changed.C()
	tcp.hold()
	done := make(chan error, 1)
	go func() { done <- s.SetReadDeadline(time.Now().Add(time.Hour)) }()
	wait(t, tcp.entered, "call of the TCP conn's SetReadDeadline")

	// The spy is inside the TCP call now.
	select {
	case <-changed:
		t.Error("Changed was notified before the deadline reached the TCP conn")
	default:
	}
	if s.mu.TryLock() {
		s.mu.Unlock()
		close(tcp.release)
		wait(t, done, "return of SetReadDeadline")
		t.Fatal("the spy passes the deadline to the TCP conn without holding its lock")
	}

	close(tcp.release)
	wait(t, changed, "notification of Changed")
	wait(t, done, "return of SetReadDeadline")
}

// TestSpyExpireUnderLock: Expire passes its past deadline to the TCP conn
// while holding the spy's lock, so it cannot land after, and overwrite, a
// deadline that a later SetReadDeadline applied.
func TestSpyExpireUnderLock(t *testing.T) {
	tcp := newHeldConn()
	s := &ConnSpy{Conn: tcp}
	if err := s.SetReadDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !tcp.lastDeadline().IsZero() {
		t.Fatalf("before Expire the TCP conn got %v, want no deadline", tcp.lastDeadline())
	}
	tcp.hold()
	done := make(chan struct{})
	go func() {
		s.Expire()
		close(done)
	}()
	wait(t, tcp.entered, "call of the TCP conn's SetReadDeadline")

	// Expire is inside the TCP call now.
	if s.mu.TryLock() {
		s.mu.Unlock()
		close(tcp.release)
		wait(t, done, "return of Expire")
		t.Fatal("Expire passes the deadline to the TCP conn without holding the spy's lock")
	}

	close(tcp.release)
	wait(t, done, "return of Expire")
	if got := tcp.lastDeadline(); !got.Equal(time.Unix(1, 0)) {
		t.Fatalf("after Expire the TCP conn has %v, want %v", got, time.Unix(1, 0))
	}
}
