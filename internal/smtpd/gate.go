package smtpd

import (
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pklnx/archivum/internal/auth"
)

// gate refuses connections before go-smtp sees them: clients outside the
// allowlist get 554, connections over the limits get 421 so that the mail
// server retries later.
//
// With evict, a new connection that finds no free slot takes the one of a
// connection that has not logged in and had no recipient accepted
// (takeSlot), so that whoever only holds connections keeps nobody out.
type gate struct {
	net.Listener
	// allowed is the allowlist; empty means any address (only with Auth).
	allowed  []netip.Prefix
	slots    chan struct{}
	hostname string
	log      *slog.Logger
	// perAddr caps the connections per client address (auth.LimitKey);
	// 0 means no cap. preAuth closes a connection that has not logged in
	// by then; 0 means no deadline. Both are set with Auth.
	perAddr   int
	preAuth   time.Duration
	afterFunc func(time.Duration, func()) (stop func() bool)
	// evict turns closing for room on: with Auth and no allowlist.
	// Connections from protected (the Microsoft networks) are never closed
	// for room, in any phase.
	evict     bool
	protected []netip.Prefix
	// mu guards byAddr, pending and the connections' states.
	mu     sync.Mutex
	byAddr map[string]int
	// pending lists the connections that may be closed for room, oldest
	// first; empty without evict.
	pending []*gatedConn
	// slotFreed, if set, is called after a connection's slot is free
	// again, for tests.
	slotFreed func()
}

func newGate(l net.Listener, allowed []netip.Prefix, maxConns int, hostname string, log *slog.Logger) *gate {
	return &gate{Listener: l, allowed: allowed, slots: make(chan struct{}, maxConns), hostname: hostname, log: log,
		byAddr: map[string]int{}}
}

func (g *gate) Accept() (net.Conn, error) {
	for {
		c, err := g.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := remoteIP(c)
		if !g.allows(ip) {
			g.log.Error("smtp connection refused", "code", 554, "client_ip", ip.String(), "reason", "address not in the allowlist")
			go reply(c, "554 5.7.1 "+g.hostname+" access denied")
			continue
		}
		// The cap per address first: an address at its cap closes nobody.
		key := auth.LimitKey(ip)
		if !g.takeAddr(key) {
			g.log.Warn("smtp connection refused", "code", 421, "client_ip", ip.String(), "reason", "too many connections from this address")
			go reply(c, "421 4.7.0 "+g.hostname+" too many connections from your address, try again later")
			continue
		}
		if !g.takeSlot() {
			g.dropAddr(key)
			g.log.Warn("smtp connection refused", "code", 421, "client_ip", ip.String(), "reason", "too many connections")
			go reply(c, "421 4.7.0 "+g.hostname+" too many connections, try again later")
			continue
		}
		gc := &gatedConn{Conn: c, g: g, key: key}
		if g.evict && !inPrefixes(ip, g.protected) {
			g.mu.Lock()
			g.pending = append(g.pending, gc)
			g.mu.Unlock()
		}
		if g.preAuth > 0 {
			gc.stop = g.afterFunc(g.preAuth, func() {
				if gc.settle(connClosing) != connPending {
					return // logged in, or closed already
				}
				g.log.Warn("smtp connection closed", "client_ip", ip.String(), "reason", "no login within "+g.preAuth.String())
				_ = gc.Close()
			})
		}
		return gc, nil
	}
}

// takeAddr counts a connection of key; false when key is at the cap.
func (g *gate) takeAddr(key string) bool {
	if g.perAddr <= 0 {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byAddr[key] >= g.perAddr {
		return false
	}
	g.byAddr[key]++
	return true
}

// dropAddr takes a connection of key off the count.
func (g *gate) dropAddr(key string) {
	if g.perAddr <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byAddr[key]--; g.byAddr[key] <= 0 {
		delete(g.byAddr, key)
	}
}

// takeSlot takes a slot for a new connection. When all are in use, it
// closes the oldest pending connection of the address that has the most of
// them; false when there is none. Only Accept calls it, so nobody else
// takes the slot that becomes free.
func (g *gate) takeSlot() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
	}
	old := g.evictable()
	if old == nil {
		return false
	}
	g.log.Warn("smtp connection closed", "client_ip", remoteIP(old.Conn).String(), "reason", "no login when all connections were in use")
	_ = old.Close() // its slot is free when Close returns
	g.slots <- struct{}{}
	return true
}

// evictable picks the pending connection to close for room and marks it as
// closing, so that a login or a recipient that is being checked now is not
// accepted any more; nil when there is none. Counting per address leaves a
// mail server its connections as long as another address holds more.
func (g *gate) evictable() *gatedConn {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := map[string]int{}
	for _, c := range g.pending {
		n[c.key]++
	}
	var old *gatedConn
	for _, c := range g.pending {
		if old == nil || n[c.key] > n[old.key] {
			old = c
		}
	}
	if old != nil {
		g.settle(old, connClosing)
	}
	return old
}

// settle moves a pending connection to state to and returns the state it
// had. The first change wins: one that is not pending stays as it is. g.mu
// is held.
func (g *gate) settle(c *gatedConn, to connState) connState {
	was := c.state
	if was == connPending {
		c.state = to
		g.pending = slices.DeleteFunc(g.pending, func(p *gatedConn) bool { return p == c })
	}
	return was
}

// release frees a connection's slot and its count per address.
func (g *gate) release(key string) {
	g.dropAddr(key)
	<-g.slots
	if g.slotFreed != nil {
		g.slotFreed()
	}
}

func (g *gate) allows(ip netip.Addr) bool {
	if len(g.allowed) == 0 {
		return true // Serve refuses an empty allowlist without Auth
	}
	for _, p := range g.allowed {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// reply sends one line and closes the connection.
func reply(c net.Conn, line string) {
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, _ = c.Write([]byte(line + "\r\n"))
	_ = c.Close()
}

func remoteIP(c net.Conn) netip.Addr {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.AddrPort().Addr().Unmap()
	}
	ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

// connState tells whether the gate may still close a connection before its
// client asks for it.
type connState int

const (
	connPending  connState = iota // no login and no accepted recipient yet
	connAccepted                  // for the rest of the connection's life
	connClosing
)

// gatedConn frees its slot when closed. With Auth it carries the pre-auth
// timer, which a login or an accepted journal address stops; from then on
// the gate does not close it for room either.
type gatedConn struct {
	net.Conn
	g     *gate
	key   string    // of the count per address
	state connState // under g.mu
	once  sync.Once
	// stop stops the pre-auth timer; nil without one. Set before Accept
	// returns the connection.
	stop func() bool
	// refusals counts refused AUTH and MAIL commands (session.refused);
	// closeAfterWrite closes the connection after the next write, the
	// answer to the last one.
	refusals        atomic.Int32
	closeAfterWrite atomic.Bool
}

func (c *gatedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if c.closeAfterWrite.Load() {
		_ = c.Close()
	}
	return n, err
}

func (c *gatedConn) Close() error {
	c.settle(connClosing)
	c.stopTimer() // it has nothing left to close
	err := c.Conn.Close()
	c.once.Do(func() { c.g.release(c.key) })
	return err
}

func (c *gatedConn) settle(to connState) connState {
	c.g.mu.Lock()
	defer c.g.mu.Unlock()
	return c.g.settle(c, to)
}

// authenticated keeps the gate from closing the connection: after a login
// or an accepted journal address. False when it is being closed already;
// then the caller must accept nothing: the client does not get the answer.
func (c *gatedConn) authenticated() bool {
	if c.settle(connAccepted) == connClosing {
		return false
	}
	c.stopTimer()
	return true
}

func (c *gatedConn) stopTimer() {
	if c.stop != nil {
		c.stop()
	}
}
