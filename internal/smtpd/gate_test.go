package smtpd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// Who gets a connection slot on a public port (AUTH=required without an
// allowlist). Every client of these tests has an address of its own choice,
// and there is no database: the lookups of secrets and journal addresses
// are fakes.

// addrConn is a connection from remote.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

func connFrom(c net.Conn, ip string) net.Conn {
	return addrConn{c, net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(ip), 1000))}
}

// addrListener gives the n-th connection the n-th address of from.
type addrListener struct {
	net.Listener
	from chan string
}

func (l addrListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return connFrom(c, <-l.from), nil
}

// hold stops a lookup until the test lets it go on; nil holds nothing.
type hold struct{ entered, resume chan struct{} }

// newHold returns a hold and the function that ends it. The lookup also
// goes on when the test ends, or the server could not stop.
func newHold(t *testing.T) (*hold, func()) {
	h := &hold{entered: make(chan struct{}, 1), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(h.resume) })
	t.Cleanup(resume)
	return h, resume
}

func (h *hold) lookup() {
	if h != nil {
		h.entered <- struct{}{}
		<-h.resume
	}
}

// wait returns once a lookup is held.
func (h *hold) wait(t *testing.T) {
	t.Helper()
	guard := time.NewTimer(testwait.Limit(t))
	defer guard.Stop()
	select {
	case <-h.entered:
	case <-guard.C:
		t.Fatal("timed out waiting for the lookup")
	}
}

// fakeJournals knows every journal address, or none, and counts the lookups.
type fakeJournals struct {
	unknown bool
	lookups atomic.Int64
}

func (f *fakeJournals) SMTPJournalAddress(context.Context, []byte, time.Time) (*store.SMTPJournal, error) {
	f.lookups.Add(1)
	if f.unknown {
		return nil, store.ErrNotFound
	}
	return &store.SMTPJournal{AccountID: 1, Enabled: true}, nil
}

// fakeLogins takes every secret as one of account 1.
type fakeLogins struct{ held *hold }

func (f *fakeLogins) SMTPLogin(context.Context, []byte, time.Time) (*store.SMTPLogin, error) {
	f.held.lookup()
	return &store.SMTPLogin{CredentialID: 1, AccountID: 1}, nil
}

func (f *fakeLogins) SMTPCredentialUsable(context.Context, int64, time.Time) error { return nil }

const (
	microsoftNet = "40.92.0.0/15"
	mailServer   = "198.51.100.7"
)

// slotFixture is a public port with 16 slots, 8 connections per address
// and the journal path on for microsoftNet.
type slotFixture struct {
	*authFixture
	journals *fakeJournals
	logins   *fakeLogins
	from     chan string
	freed    testwait.Signal
	frees    atomic.Int64
	open     []*rawClient
	// stop ends every connection and the server.
	stop func()
}

func newSlotFixture(t *testing.T, configure func(*Server)) *slotFixture {
	t.Helper()
	serverTLS, roots := tlsPair(t)
	f := &slotFixture{journals: &fakeJournals{}, logins: &fakeLogins{}, from: make(chan string, 1)}
	logs := &syncBuffer{}
	f.authFixture = &authFixture{timers: &fakeTimers{}, roots: roots}
	s := &Server{
		Logger: slog.New(slog.NewTextHandler(logs, nil)), Hostname: "archive.test", Auth: true, TLS: serverTLS,
		MicrosoftNetworks: []netip.Prefix{netip.MustParsePrefix(microsoftNet)},
		journals:          f.journals, logins: f.logins, afterFunc: f.timers.after,
		receive: func(context.Context, int64, store.MessageMeta, store.Envelope, func() bool) (store.ReceiveResult, error) {
			return store.ReceiveResult{}, nil
		},
		slotFreed: func() { f.frees.Add(1); f.freed.Notify() },
	}
	if configure != nil {
		configure(s)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.fixture = &fixture{t: t, srv: s, addr: l.Addr().String(), logs: logs}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, addrListener{l, f.from}) }()
	f.stop = sync.OnceFunc(func() {
		for _, c := range f.open {
			_ = c.conn.Close()
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	t.Cleanup(f.stop)
	return f
}

// dial connects from ip and returns the greeting's code. A connection
// closed for room is closed before the greeting of the one that took its
// slot.
func (f *slotFixture) dial(ip string) (*rawClient, int) {
	f.t.Helper()
	f.from <- ip
	c, code := f.raw()
	// A hang guard: no read of these tests waits for longer.
	if err := c.conn.SetDeadline(time.Now().Add(testwait.Limit(f.t))); err != nil {
		f.t.Fatal(err)
	}
	f.open = append(f.open, c)
	return c, code
}

// mustDial is dial for a client that has to get in.
func (f *slotFixture) mustDial(ip string) *rawClient {
	f.t.Helper()
	c, code := f.dial(ip)
	if code != 220 {
		f.t.Fatalf("connection from %s: %d, want 220", ip, code)
	}
	return c
}

// logIn starts TLS and logs in.
func (f *slotFixture) logIn(c *rawClient) {
	f.t.Helper()
	c.startTLS(f.roots)
	c.must(235, "AUTH PLAIN %s", plain("", "smtp-1", newSecret(f.t)))
}

// renew closes the client's connection and opens a new one from ip.
func (f *slotFixture) renew(c *rawClient, ip string) *rawClient {
	f.t.Helper()
	if !closed(c) {
		before := f.frees.Load()
		_ = c.conn.Close()
		testwait.Until(f.t, &f.freed, "the closed connection's slot", func() bool { return f.frees.Load() > before })
	}
	c, _ = f.dial(ip)
	return c
}

// closed tells whether the server closed the connection.
func closed(c *rawClient) bool {
	code, _ := c.cmd("NOOP")
	return code == 0
}

func newSecret(t *testing.T) string {
	t.Helper()
	secret, _, _, err := auth.NewSMTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func newJournalLocal(t *testing.T) string {
	t.Helper()
	local, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	return local
}

// net64 is an address in the n-th /64, counted from 0.
func net64(n int) string { return fmt.Sprintf("2001:db8:1:%x::1", n+1) }

const closedForRoom = `reason="no login when all connections were in use"`

// Two addresses hold every slot and renew their connections all the time:
// a mail server gets in at its first try, stays in while they go on, and
// logs in.
//
// Counter-proof: without closing for room it gets 421.
func TestSlotsRenewing(t *testing.T) {
	f := newSlotFixture(t, nil)
	ips := []string{"192.0.2.1", "192.0.2.2"}
	var held []*rawClient
	for i := range DefaultMaxConns {
		held = append(held, f.mustDial(ips[i%2]))
	}
	c := f.mustDial(mailServer)
	for range 3 {
		for i := range held {
			held[i] = f.renew(held[i], ips[i%2])
		}
	}
	f.logIn(c)
	f.logHas(`level=WARN msg="smtp connection closed" client_ip=192.0.2.1 ` + closedForRoom)
	f.logLacks("client_ip=" + mailServer + " reason")
}

// Three addresses that only keep dialling keep the mail server out as
// little.
//
// Counter-proof: without closing for room it gets 421.
func TestSlotsDialling(t *testing.T) {
	f := newSlotFixture(t, nil)
	dial := func() {
		for i := range 90 {
			f.dial(fmt.Sprintf("192.0.2.%d", i%3+1))
		}
	}
	dial()
	c := f.mustDial(mailServer)
	dial()
	f.logIn(c)
}

// The connection to close comes from the address with the most without a
// login: a site with 5 logins in progress keeps them while two others open
// 300 connections. An address at its cap closes nobody.
//
// Counter-proofs: the oldest of all instead closes the site's; the slot
// before the cap per address closes one for the refused client.
func TestSlotsFairShare(t *testing.T) {
	f := newSlotFixture(t, nil)
	var site []*rawClient
	for range 5 {
		site = append(site, f.mustDial(mailServer))
	}
	for i := range 300 {
		f.dial(fmt.Sprintf("192.0.2.%d", i%2+1))
	}
	for i, c := range site {
		if closed(c) {
			t.Errorf("login %d of the site was closed", i+1)
		}
	}

	g := newSlotFixture(t, nil)
	for i := range DefaultMaxConns {
		g.mustDial(fmt.Sprintf("192.0.2.%d", i%2+1))
	}
	if _, code := g.dial("192.0.2.1"); code != 421 {
		t.Errorf("above the cap per address: %d", code)
	}
	g.logHas(`reason="too many connections from this address"`)
	g.logLacks(closedForRoom)
}

// Every client comes from one address (a proxy) with a high cap: a new
// connection takes the place of the oldest one without a login.
//
// Counter-proof: without closing for room it gets 421.
func TestSlotsSharedAddress(t *testing.T) {
	f := newSlotFixture(t, func(s *Server) { s.MaxConnsPerAddr = 64 })
	var idle []*rawClient
	for range DefaultMaxConns {
		idle = append(idle, f.mustDial("192.0.2.1"))
	}
	f.mustDial("192.0.2.1")
	f.mustDial(mailServer)
	for i, c := range idle {
		if got, want := closed(c), i < 2; got != want {
			t.Errorf("connection %d closed: %v, want %v", i+1, got, want)
		}
	}
}

// The addresses of an IPv6 /64 count as one: 8 connections.
//
// Counter-proof: counted per address, all of them get in.
func TestSlotsOnePer64(t *testing.T) {
	f := newSlotFixture(t, nil)
	in := 0
	for i := range 100 {
		if _, code := f.dial(fmt.Sprintf("2001:db8:1:1::%x", i+1)); code == 220 {
			in++
		}
	}
	if in != DefaultMaxConnsPerAddr {
		t.Errorf("%d connections, want %d", in, DefaultMaxConnsPerAddr)
	}
	f.logLacks(closedForRoom)
}

// What remains (docs/guide/operations.md, "Connections"): with one
// connection each from as many addresses as there are slots, a login in
// progress survives 15 new connections and is closed by the 16th.
//
// Counter-proof: with the newest closed instead of the oldest, the 1st
// closes it.
func TestSlotsSpread(t *testing.T) {
	f := newSlotFixture(t, nil)
	n := 0
	next := func() { n++; f.mustDial(net64(n)) }
	for range 40 {
		next()
	}
	c := f.mustDial(mailServer)
	for range DefaultMaxConns - 1 {
		next()
	}
	if closed(c) {
		t.Fatal("closed by the 15th connection or an earlier one")
	}
	next()
	if !closed(c) {
		t.Error("the 16th connection did not close it")
	}
}

// Connections from the Microsoft networks are never closed for room,
// whatever phase they are in and however many connections others open; a new
// one gets in at once and its recipient is accepted.
//
// Counter-proofs: with these connections closable too they are closed;
// without closing for room the new one gets 421.
func TestSlotsJournalUnderFlood(t *testing.T) {
	f := newSlotFixture(t, nil)
	greeted := f.mustDial("40.92.0.1")
	mail := f.mustDial("40.92.0.2")
	mail.startTLS(f.roots)
	mail.must(250, "MAIL FROM:<>")
	rcpt := f.mustDial("40.92.0.3")
	rcpt.startTLS(f.roots)
	rcpt.must(250, "MAIL FROM:<>")
	rcpt.must(250, "RCPT TO:<%s@archive.test>", newJournalLocal(t))
	for i := range 300 {
		f.dial(net64(i))                         // one each from many addresses
		f.dial(fmt.Sprintf("192.0.2.%d", i%5+1)) // many from a few
	}
	for phase, c := range map[string]*rawClient{"greeting": greeted, "MAIL": mail, "RCPT": rcpt} {
		if closed(c) {
			t.Errorf("a journal connection after %s was closed", phase)
		}
	}
	c := f.mustDial("40.92.0.4")
	c.startTLS(f.roots)
	c.must(250, "MAIL FROM:<>")
	c.must(250, "RCPT TO:<%s@archive.test>", newJournalLocal(t))
	f.logLacks("client_ip=40.92.")
}

// With an allowlist, and without Auth, nothing is closed for room: more
// connections get 421 as before.
//
// Counter-proof: with evict always on, the new connections get in.
func TestSlotsAllowlistUnchanged(t *testing.T) {
	all := []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}
	for name, configure := range map[string]func(*Server){
		"allowlist": func(s *Server) { s.Allowed = all },
		"off":       func(s *Server) { s.Allowed, s.Auth, s.MicrosoftNetworks = all, false, nil },
	} {
		f := newSlotFixture(t, configure)
		var idle []*rawClient
		for i := range DefaultMaxConns {
			idle = append(idle, f.mustDial(net64(i)))
		}
		for _, ip := range []string{mailServer, "40.92.0.1"} {
			if _, code := f.dial(ip); code != 421 {
				t.Errorf("%s: connection 17 from %s: %d, want 421", name, ip, code)
			}
		}
		if slices.ContainsFunc(idle, closed) {
			t.Errorf("%s: a connection was closed", name)
		}
		f.logLacks("smtp connection closed")
	}
}

// A connection closed for room while its login is being checked does not
// log in.
//
// Counter-proof: with the result of authenticated ignored it does, and the
// log says so.
func TestSlotsLoginRace(t *testing.T) {
	f := newSlotFixture(t, nil)
	h, resume := newHold(t)
	f.logins.held = h
	c := f.mustDial("192.0.2.1")
	c.startTLS(f.roots)
	if err := c.text.PrintfLine("AUTH PLAIN %s", plain("", "smtp-1", newSecret(t))); err != nil {
		t.Fatal(err)
	}
	h.wait(t)
	for i := range DefaultMaxConns - 1 {
		f.mustDial(net64(i))
	}
	f.mustDial("40.92.0.1")
	resume()
	if code, msg, _ := c.text.ReadResponse(0); code != 0 {
		t.Errorf("answered %d %s", code, msg)
	}
	f.stop() // every handler has ended
	f.logHas("client_ip=192.0.2.1 " + closedForRoom)
	f.logLacks(`msg="smtp auth"`)
}

// A pre-auth timer that runs already as it is stopped does nothing to a
// connection whose journal address was accepted, nor to one that was closed
// for room.
//
// Counter-proof: a timer that does not look at the state closes the first
// one and logs a line for the second.
func TestPreAuthTimerAfterAccept(t *testing.T) {
	f := newSlotFixture(t, nil)
	accepted := f.mustDial("40.92.0.1")
	accepted.startTLS(f.roots)
	accepted.must(250, "MAIL FROM:<>")
	accepted.must(250, "RCPT TO:<%s@archive.test>", newJournalLocal(t))
	timer, _ := f.timers.timer(t, 0)
	timer.f()
	if closed(accepted) {
		t.Error("the timer closed a connection with an accepted recipient")
	}
	f.logLacks("smtp connection closed")

	// 16 more: the last one closes the first of them.
	for i := range DefaultMaxConns {
		f.mustDial(net64(i))
	}
	timer, _ = f.timers.timer(t, 1)
	timer.f()
	f.logHas("client_ip=" + net64(0) + " " + closedForRoom)
	f.logLacks("no login within")
}

// The other way round: the pre-auth timer closes the connection while a
// journal address is being checked. The address is not accepted.
//
// Counter-proof: with the result of authenticated ignored it is.
func TestJournalRcptAfterTimer(t *testing.T) {
	timers := &fakeTimers{}
	s := &Server{Logger: slog.New(slog.DiscardHandler), Auth: true, journals: &fakeJournals{}, Now: time.Now}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := newGate(l, nil, 1, "archive.test", s.Logger)
	g.preAuth, g.afterFunc = time.Minute, timers.after
	// The session itself: a client sees no answer on a closed connection.
	sessions := make(chan *session, 1)
	srv := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) {
		ss := &session{s: s, conn: c}
		sessions <- ss
		return ss, nil
	}))
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(g) }()
	t.Cleanup(func() { _ = srv.Close(); <-done })
	f := &fixture{t: t, addr: l.Addr().String()}
	c, _ := f.raw()
	c.must(250, "EHLO mx.example.com")
	ss := <-sessions

	if !timers.fire(t, 0) {
		t.Fatal("the timer was stopped")
	}
	_, err = ss.journalRcpt(newJournalLocal(t)+"@archive.test", "")
	if code(err) != 451 || ss.jaccount != 0 {
		t.Errorf("on a closed connection: %v, account %d; want 451 and no account", err, ss.jaccount)
	}
}

// connListener hands out its connections, then io.EOF.
type connListener struct {
	net.Listener
	conns []net.Conn
}

func (l *connListener) Accept() (net.Conn, error) {
	if len(l.conns) == 0 {
		return nil, io.EOF
	}
	c := l.conns[0]
	l.conns = l.conns[1:]
	return c, nil
}

// A login, a close for room and, in half of the runs, the client leaving,
// all at the same moment: the login and the close for room never both win,
// and no slot is lost or freed twice. Run with -race.
//
// Counter-proofs: without the lock in gatedConn.settle the race detector
// reports it; without the state change in evictable both win.
func TestSlotAccounting(t *testing.T) {
	for run := range 2000 {
		leaves := run%2 == 1
		client, server := net.Pipe()
		client2, server2 := net.Pipe()
		logs := &syncBuffer{}
		g := newGate(&connListener{conns: []net.Conn{connFrom(server, "192.0.2.1")}}, nil, 1, "archive.test", slog.New(slog.NewTextHandler(logs, nil)))
		g.evict, g.perAddr = true, 8
		var frees atomic.Int64
		g.slotFreed = func() { frees.Add(1) }
		c, err := g.Accept()
		if err != nil {
			t.Fatal(err)
		}
		gc := c.(*gatedConn)
		g.Listener.(*connListener).conns = []net.Conn{connFrom(server2, mailServer)}

		var (
			handler, both sync.WaitGroup
			loggedIn      bool
			second        net.Conn
		)
		// The handler: it reads until the connection ends and closes it.
		handler.Go(func() {
			_, _ = io.Copy(io.Discard, gc)
			_ = gc.Close()
		})
		start := make(chan struct{})
		both.Go(func() { <-start; loggedIn = gc.authenticated() })
		both.Go(func() { <-start; second, _ = g.Accept() }) // nil: refused
		if leaves {
			both.Go(func() { <-start; _ = client.Close() })
		}
		close(start)
		both.Wait()

		forRoom := strings.Contains(logs.String(), closedForRoom)
		if loggedIn && forRoom {
			t.Fatalf("run %d: logged in and closed for room", run)
		}
		if !leaves && loggedIn == (second != nil) {
			t.Fatalf("run %d: logged in %v, the new connection got in %v", run, loggedIn, second != nil)
		}
		_ = client.Close()
		handler.Wait()
		used := 0
		if second != nil {
			used = 1
		}
		g.mu.Lock()
		addrs, pending := len(g.byAddr), len(g.pending)
		g.mu.Unlock()
		if len(g.slots) != used || addrs != used || pending != used || frees.Load() != 1 {
			t.Fatalf("run %d: %d slots, %d addresses, %d pending, want %d each; %d slots freed, want 1",
				run, len(g.slots), addrs, pending, used, frees.Load())
		}
		if second != nil {
			_ = second.Close()
		}
		_ = client2.Close() // ends the goroutine that answers 421
	}
}

// Connections that logged in, after RCPT or in DATA as well, are never
// closed for room: a new client gets 421, and the messages are stored.
//
// Counter-proof: without the state change of a login the new clients get
// in and the logins are closed.
func TestSlotsAcceptedNotClosed(t *testing.T) {
	inData, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	f := newAuthFixture(t, func(s *Server) {
		s.MaxConns, s.MaxConnsPerAddr = 3, 64
		s.beforeData = func() {
			once.Do(func() { inData <- struct{}{}; <-release })
		}
	})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	secret, _ := f.secret(f.journal, 0)
	login := func() *rawClient {
		c, code := f.login(auth.SMTPUsername(f.journal.ID), secret)
		if code != 235 {
			t.Fatalf("AUTH: %d", code)
		}
		return c
	}
	idle, rcpt, data := login(), login(), login()
	for _, c := range []*rawClient{rcpt, data} {
		c.must(250, "MAIL FROM:<sender@example.com>")
		c.must(250, "RCPT TO:<archive+alice=example.com@archive.test>")
	}
	send := func(c *rawClient, subject string) {
		c.must(354, "DATA")
		w := c.text.DotWriter()
		if _, err := w.Write([]byte(message(subject))); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(c *rawClient, subject string) {
		t.Helper()
		if code, msg, err := c.text.ReadResponse(0); code != 250 {
			t.Fatalf("%s: %d %s %v", subject, code, msg, err)
		}
		if got := f.envelopes(subject); !slices.Equal(got["journal"], []string{"alice@example.com"}) {
			t.Errorf("%s: envelopes %v", subject, got)
		}
	}
	send(data, "wombat")
	guard := time.NewTimer(testwait.Limit(t))
	defer guard.Stop()
	select {
	case <-inData:
	case <-guard.C:
		t.Fatal("timed out waiting for DATA")
	}
	for range 20 {
		if _, code := f.raw(); code != 421 {
			t.Fatalf("a new connection: %d, want 421", code)
		}
	}
	resume()
	stored(data, "wombat")
	send(rcpt, "numbat")
	stored(rcpt, "numbat")
	idle.must(250, "NOOP")
	f.logLacks("smtp connection closed")
}

const (
	rcptCapLine = `level=WARN msg="smtp recipient deferred" code=452 client_ip=%s reason="more than 100 refused recipients on this connection"`
	mailCapLine = `level=WARN msg="smtp connection closed" client_ip=%s reason="100 refused recipients"`
)

// checkRcptCap expects a connection at the cap: every recipient gets 452,
// logged once.
func checkRcptCap(t *testing.T, f *fixture, c *rawClient, ip, rcpt string) {
	t.Helper()
	for range 3 {
		if msg := c.must(452, "RCPT TO:<%s>", rcpt); msg != "4.5.3 too many refused recipients, try again later" {
			t.Errorf("RCPT above the cap: %s", msg)
		}
	}
	if n := strings.Count(f.logs.String(), fmt.Sprintf(rcptCapLine, ip)); n != 1 {
		t.Errorf("%d lines for 3 recipients above the cap, want 1:\n%s", n, f.logs)
	}
}

// checkMailCap expects the next message of such a connection to get 421 and
// the connection to be closed.
func checkMailCap(t *testing.T, f *fixture, c *rawClient, ip string) {
	t.Helper()
	if msg := c.must(421, "MAIL FROM:<sender@example.com>"); msg != "4.7.0 too many refused recipients, try again later" {
		t.Errorf("MAIL above the cap: %s", msg)
	}
	if !closed(c) {
		t.Error("the connection stayed open")
	}
	if n := strings.Count(f.logs.String(), fmt.Sprintf(mailCapLine, ip)); n != 1 {
		t.Errorf("%d lines for the close, want 1:\n%s", n, f.logs)
	}
}

// After 100 recipients refused with 550 a connection without a login gets
// no further lookup; RSET and a new message do not start the count again.
// Recipients answered with 451 do not count: they come back with every
// retry.
//
// Counter-proofs: without the cap the 101st gets 550; with the count
// dropped by Reset as well; with 451 counted the valid address gets 452.
func TestRefusedRcptCapJournal(t *testing.T) {
	const ip = "40.92.0.1"
	f := newSlotFixture(t, nil)
	f.journals.unknown = true
	c := f.mustDial(ip)
	c.startTLS(f.roots)
	c.must(250, "MAIL FROM:<>")
	for i := range maxRefusedRcpts {
		if i == 60 {
			c.must(250, "RSET")
			c.must(250, "EHLO mx.example.com")
			c.must(250, "MAIL FROM:<>")
		}
		c.must(550, "RCPT TO:<%s@archive.test>", newJournalLocal(t))
	}
	checkRcptCap(t, f.fixture, c, ip, newJournalLocal(t)+"@archive.test")
	if n := f.journals.lookups.Load(); n != maxRefusedRcpts {
		t.Errorf("%d lookups, want %d", n, maxRefusedRcpts)
	}
	checkMailCap(t, f.fixture, c, ip)

	g := newSlotFixture(t, nil)
	c = g.mustDial(ip)
	c.startTLS(g.roots)
	c.must(250, "MAIL FROM:<>")
	for range maxRefusedRcpts + 1 {
		c.must(451, "RCPT TO:<someone@archive.test>")
	}
	c.must(250, "RCPT TO:<%s@archive.test>", newJournalLocal(t))
}

// The same with a login: a recipient accepted before the cap still gets
// the message, and addresses of another account (451) do not count. Without
// Auth there is no cap.
//
// Counter-proofs: without the cap the 101st gets 550; with 451 counted the
// account's own address gets 452; with the cap in off mode as well.
func TestRefusedRcptCapLogin(t *testing.T) {
	f := newAuthFixture(t, nil)
	f.account("other", "other@archive.test")
	secret, _ := f.secret(f.journal, 0)
	c, code := f.login(auth.SMTPUsername(f.journal.ID), secret)
	if code != 235 {
		t.Fatalf("AUTH: %d", code)
	}
	c.must(250, "MAIL FROM:<sender@example.com>")
	for range maxRefusedRcpts + 1 {
		c.must(451, "RCPT TO:<other@archive.test>")
	}
	c.must(250, "RCPT TO:<archive+alice=example.com@archive.test>")
	for range maxRefusedRcpts {
		c.must(550, "RCPT TO:<nobody@archive.test>")
	}
	checkRcptCap(t, f.fixture, c, "127.0.0.1", "archive@archive.test")
	c.must(354, "DATA")
	w := c.text.DotWriter()
	if _, err := w.Write([]byte(message("wombat"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if code, msg, err := c.text.ReadResponse(0); code != 250 {
		t.Fatalf("end of data: %d %s %v", code, msg, err)
	}
	if got := f.envelopes("wombat"); !slices.Equal(got["journal"], []string{"alice@example.com"}) {
		t.Errorf("envelopes %v", got)
	}
	checkMailCap(t, f.fixture, c, "127.0.0.1")

	off := newFixture(t, nil)
	c, _ = off.raw()
	c.must(250, "EHLO mx.example.com")
	c.must(250, "MAIL FROM:<sender@example.com>")
	for range maxRefusedRcpts + 1 {
		c.must(550, "RCPT TO:<nobody@archive.test>")
	}
	c.must(250, "RCPT TO:<archive@archive.test>")
}
