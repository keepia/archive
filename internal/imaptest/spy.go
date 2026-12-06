package imaptest

import (
	"net"
	"sync"
	"time"

	"github.com/keepia/archive/internal/testwait"
)

// SpyWrap returns a function for imapsync.Config.WrapConn that puts a new
// ConnSpy between the client and its TCP connection, and a channel that
// hands out each spy once the dial has created it.
func SpyWrap() (wrap func(net.Conn) net.Conn, spies <-chan *ConnSpy) {
	ch := make(chan *ConnSpy, 16)
	return func(c net.Conn) net.Conn {
		s := &ConnSpy{Conn: c}
		ch <- s
		return s
	}, ch
}

// ConnSpy sits between the metered conn and the TCP conn. It records the
// read deadlines it is asked to arm but never lets real time expire them;
// Expire does, at once.
type ConnSpy struct {
	net.Conn
	// Changed is notified after every SetReadDeadline, once its deadline
	// is applied to the TCP conn.
	Changed testwait.Signal

	mu      sync.Mutex
	armed   time.Time
	armedAt time.Time
	history []time.Time
	expired bool
}

// SetReadDeadline records t and, while holding the lock, applies it to
// the TCP conn: before Expire no deadline, after Expire one in the past
// whenever t is not zero. Only then does it notify Changed, so a waiter
// woken by Changed finds the deadline applied, and an Expire it calls
// next cannot be undone by this call (keepia/archive#74).
func (s *ConnSpy) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.armed, s.armedAt = t, time.Now()
	s.history = append(s.history, t)
	tcp := time.Time{}
	if s.expired && !t.IsZero() {
		tcp = time.Unix(1, 0)
	}
	err := s.Conn.SetReadDeadline(tcp)
	s.mu.Unlock()
	s.Changed.Notify()
	return err
}

// Armed returns the read deadline in force, zero if none, and when it was
// set.
func (s *ConnSpy) Armed() (deadline, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.armed, s.armedAt
}

// Expire makes the armed deadline pass now: a blocked Read returns
// os.ErrDeadlineExceeded. It applies the past deadline while holding the
// lock, so it cannot land after, and overwrite, a deadline that a later
// SetReadDeadline applied.
func (s *ConnSpy) Expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expired = true
	if !s.armed.IsZero() {
		_ = s.Conn.SetReadDeadline(time.Unix(1, 0))
	}
}
