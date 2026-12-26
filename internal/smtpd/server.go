// Package smtpd receives copies of every message from a mail server over
// SMTP (journaling) and stores them in smtp accounts.
//
// A message is acknowledged with 250 only after it is stored for every
// account it is addressed to; any failure answers 451 and the mail server
// retries. Mail servers drop a BCC copy that gets a 5xx without telling
// anyone, so every 5xx is logged at error level.
//
// At a storage limit (#397) a recipient is deferred with 452 4.3.1, never
// refused with a 5xx: from overflow on (the quota plus the SMTP overflow
// share) of its customer group or the instance, and at disk_low.
//
// With Auth on (#395), a mail server logs in with the SMTP secret of one smtp
// account over STARTTLS, and hands over mail only for that account. Without
// it, the allowlist is the only gate. With Auth and MicrosoftNetworks,
// Exchange Online hands over journal reports without a login, over TLS, to
// a journal address of one smtp account (pklnx/archivum#21, journal.go);
// the archive stores the original message from the report (jreport).
package smtpd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/jreport"
	"github.com/pklnx/archivum/internal/quota"
	"github.com/pklnx/archivum/internal/store"
)

// Defaults for the limits of a Server.
const (
	DefaultMaxSize  = 50 << 20
	DefaultMaxConns = 16
	// DefaultMaxConnsPerAddr caps the connections of one client address
	// (IPv6: one /64) with Auth.
	DefaultMaxConnsPerAddr = 8
	// DefaultPreAuthTimeout is how long a connection may stay open
	// without logging in, with Auth.
	DefaultPreAuthTimeout = time.Minute
	DefaultMaxRecipients  = 100
	DefaultReadTimeout    = 5 * time.Minute
	DefaultWriteTimeout   = time.Minute
	// ShutdownGrace is how long Serve waits for open connections to end
	// after its context is cancelled.
	ShutdownGrace = 30 * time.Second
	// maxLineLength is far above RFC 5321's 1000: the archive stores what
	// arrives, and a refused line would keep the message queued for good.
	maxLineLength = 1 << 20
	// storeTimeout bounds each step of storing a message after DATA: the
	// store lookup, the check against the search index, and the save into
	// one account.
	storeTimeout = 2 * time.Minute
	// deliveryTimeout bounds the saves into all accounts of a message
	// together: as long as a sender should wait for the answer (RFC 5321,
	// 4.5.3.2.6). The retry goes on with the accounts that are missing.
	deliveryTimeout = 10 * time.Minute
	// queryTimeout bounds one lookup of an address or a login.
	queryTimeout = 30 * time.Second
	// maxRefusals is how many refused AUTH and MAIL commands a connection
	// gets before it is closed. A mail server that is set up right gets
	// none; one that is not (no TLS, no or an old secret) gets one per
	// attempt and Postfix then ends the session, so 3 leaves room for a
	// retry of AUTH and a MAIL on the same connection. go-smtp closes after
	// 3 protocol errors as well. Without the cap, pipelined refusals cost
	// a client a few bytes each and the log about 4 times as much.
	maxRefusals = 3
	// maxRefusedRcpts is how many recipients a connection may have refused
	// with 550, with Auth, before it learns nothing more about addresses.
	// Only 550 counts: those recipients leave the sender's queue, so every
	// retry gets further, while a 451 stays in it.
	maxRefusedRcpts = 100
)

// Server receives mail for smtp accounts.
type Server struct {
	Store  *store.Store
	Blobs  *blobstore.Store
	Logger *slog.Logger
	// Allowed lists the networks clients may connect from. Required
	// without Auth; with Auth, empty means any address.
	Allowed []netip.Prefix
	// Hostname is the name in the greeting.
	Hostname string
	// TLS turns STARTTLS on; nil leaves it off. Required with Auth.
	TLS *tls.Config
	// Auth makes clients log in with an SMTP secret (AUTH PLAIN or LOGIN,
	// only after STARTTLS) before MAIL; a login hands over mail only for
	// its own smtp account.
	Auth bool
	// Limiter counts failed logins per client address (auth.LimitKey);
	// nil: a new one. Not the web server's.
	Limiter *auth.Limiter
	// MaxConnsPerAddr caps the connections of one client address with
	// Auth (default DefaultMaxConnsPerAddr); without Auth there is none.
	MaxConnsPerAddr int
	// PreAuthTimeout is how long a connection may stay open without a
	// login, with Auth (default DefaultPreAuthTimeout).
	PreAuthTimeout time.Duration
	MaxSize        int64
	MaxConns       int
	MaxRecipients  int
	ReadTimeout    time.Duration
	WriteTimeout   time.Duration
	// Now is the clock of envelopes and of the expiry of SMTP secrets.
	Now func() time.Time
	// Storage is the storage gate (#397); nil accepts without a limit.
	Storage *quota.Gate
	// MicrosoftNetworks turns the journal path on (pklnx/archivum#21,
	// journal.go): clients in these ranges may hand over journal reports
	// without a login, over TLS, to a journal address. Only with Auth;
	// nil: off.
	MicrosoftNetworks []netip.Prefix

	// slotFreed, if set, is called after a connection's slot (MaxConns)
	// is free again; tests set it.
	slotFreed func()
	// logins checks SMTP secrets; tests replace it.
	logins loginStore
	// journals looks up journal addresses; tests replace it.
	journals journalStore
	// journalLog rate-limits the log lines of refused journal addresses.
	journalLog journalLog
	// refusalLimit is maxRefusals; tests raise it.
	refusalLimit int
	// afterFunc starts the pre-auth timer; tests replace it.
	afterFunc func(time.Duration, func()) (stop func() bool)
	// receive stores a message for one account; tests replace it.
	receive func(ctx context.Context, account int64, meta store.MessageMeta, env store.Envelope, fileExists func() bool) (store.ReceiveResult, error)
	// saveFor is deliveryTimeout; tests shorten it.
	saveFor time.Duration
	// inflight counts messages being stored, so that Serve can wait for
	// them after closing the connections.
	inflight sync.WaitGroup
	// storageLog rate-limits the log lines of storage deferrals.
	storageLog storageLog
	// storageDeferrals counts the recipients deferred for storage.
	storageDeferrals atomic.Uint64
	// beforeData, if set, is called at the start of Data; tests set it.
	beforeData func()
}

func (s *Server) defaults() {
	if s.MaxSize <= 0 {
		s.MaxSize = DefaultMaxSize
	}
	if s.MaxConns <= 0 {
		s.MaxConns = DefaultMaxConns
	}
	if s.MaxRecipients <= 0 {
		s.MaxRecipients = DefaultMaxRecipients
	}
	if s.ReadTimeout <= 0 {
		s.ReadTimeout = DefaultReadTimeout
	}
	if s.WriteTimeout <= 0 {
		s.WriteTimeout = DefaultWriteTimeout
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Hostname == "" {
		s.Hostname = "localhost"
	}
	if s.saveFor <= 0 {
		s.saveFor = deliveryTimeout
	}
	if s.receive == nil {
		s.receive = s.Store.ReceiveMessage
	}
	if s.logins == nil {
		s.logins = s.Store
	}
	if s.journals == nil {
		s.journals = s.Store
	}
	if s.refusalLimit <= 0 {
		s.refusalLimit = maxRefusals
	}
	if s.Limiter == nil {
		s.Limiter = auth.NewLimiter()
	}
	if s.MaxConnsPerAddr <= 0 {
		s.MaxConnsPerAddr = DefaultMaxConnsPerAddr
	}
	if s.PreAuthTimeout <= 0 {
		s.PreAuthTimeout = DefaultPreAuthTimeout
	}
	if s.afterFunc == nil {
		s.afterFunc = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
}

// loginStore is what the server asks the store about SMTP secrets.
type loginStore interface {
	SMTPLogin(ctx context.Context, hash []byte, now time.Time) (*store.SMTPLogin, error)
	SMTPCredentialUsable(ctx context.Context, id int64, now time.Time) error
}

// ListenAndServe listens on addr and serves until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, l)
}

// Serve accepts connections on l until ctx is cancelled. Then it stops
// accepting, gives open connections ShutdownGrace to end, closes the rest
// and waits for messages that are being stored.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	if len(s.Allowed) == 0 && !s.Auth {
		_ = l.Close()
		return errors.New("smtp: no allowed networks")
	}
	if s.Auth && s.TLS == nil {
		_ = l.Close()
		return errors.New("smtp: authentication needs TLS")
	}
	if len(s.MicrosoftNetworks) > 0 && !s.Auth {
		_ = l.Close()
		return errors.New("smtp: the Microsoft networks need authentication")
	}
	s.defaults()
	if len(s.MicrosoftNetworks) > 0 {
		// The allowlist still applies: a range it does not cover cannot
		// deliver.
		if out := UncoveredNetworks(s.MicrosoftNetworks, s.Allowed); len(out) > 0 {
			names := make([]string, len(out))
			for i, p := range out {
				names[i] = p.String()
			}
			s.Logger.Warn("smtp microsoft networks not covered by the allowlist", "networks", names,
				"hint", "Exchange Online cannot deliver from these ranges")
		}
	}
	srv := smtp.NewServer(smtp.BackendFunc(s.newSession))
	srv.Domain = s.Hostname
	srv.TLSConfig = s.TLS
	srv.MaxMessageBytes = s.MaxSize
	srv.MaxRecipients = s.MaxRecipients
	srv.MaxLineLength = maxLineLength
	srv.ReadTimeout = s.ReadTimeout
	srv.WriteTimeout = s.WriteTimeout
	srv.EnableSMTPUTF8 = true
	srv.ErrorLog = slogPrinter{s.Logger}

	errc := make(chan error, 1)
	g := newGate(l, s.Allowed, s.MaxConns, s.Hostname, s.Logger)
	g.slotFreed = s.slotFreed
	if s.Auth {
		g.perAddr, g.preAuth, g.afterFunc = s.MaxConnsPerAddr, s.PreAuthTimeout, s.afterFunc
		g.evict, g.protected = len(s.Allowed) == 0, s.MicrosoftNetworks
	}
	go func() { errc <- srv.Serve(g) }()
	select {
	case err := <-errc:
		s.inflight.Wait()
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), ShutdownGrace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
	}
	<-errc
	s.inflight.Wait()
	return nil
}

func (s *Server) newSession(c *smtp.Conn) (smtp.Session, error) {
	return &session{s: s, conn: c, ip: remoteIP(c.Conn())}, nil
}

// recipient is an accepted RCPT TO.
type recipient struct {
	account  int64
	original string
	// group is the account owner's customer group (nil without an
	// owner), for the storage gate.
	group *int64
	// journal marks a journal address: the envelope comes from the
	// report, never from the address.
	journal bool
}

type session struct {
	s    *Server
	conn *smtp.Conn
	ip   netip.Addr
	// cred and account are the login of AUTH (0 without one). Reset keeps
	// them: a mail server sends many messages per login. STARTTLS starts a
	// new session, which drops them.
	cred    int64
	account int64
	// jaccount is the account of the transaction's journal addresses,
	// without a login (journal.go); Reset drops it.
	jaccount int64
	// from is the MAIL FROM for the envelope, shownFrom for logs
	// (setFrom).
	from      string
	shownFrom string
	rcpts     []recipient
	raw       []string // RCPT TO as received, redacted, for logs
	// refusedRcpts counts the recipients refused with 550, with Auth
	// (maxRefusedRcpts); Reset keeps it. rcptCapLogged tells that the
	// first one above the cap was logged.
	refusedRcpts  int
	rcptCapLogged bool
}

func (ss *session) Reset() {
	ss.from, ss.shownFrom, ss.rcpts, ss.raw, ss.jaccount = "", "", nil, nil, 0
}

func (ss *session) Logout() error { return nil }

// tls reports whether the connection runs over TLS.
func (ss *session) tls() bool {
	if ss.conn == nil {
		return false
	}
	_, ok := ss.conn.TLSConnectionState()
	return ok
}

// Mail starts a message. With Auth it checks first, in this order, and
// answers 451 so that the mail server keeps the copy queued (a 5xx would
// drop it without a notice): TLS, a login, and that the login's secret
// still works now (revoked or expired since AUTH). Without a login, a
// client over TLS in MicrosoftNetworks may go on to RCPT, which takes
// only journal addresses from it. Before all that, a connection with
// maxRefusedRcpts refused recipients gets 421 and is closed.
func (ss *session) Mail(from string, _ *smtp.MailOptions) error {
	ss.Reset()
	if ss.s.Auth {
		if ss.closing() {
			return errMailRefused
		}
		if ss.refusedRcpts >= maxRefusedRcpts {
			if g := ss.gate(); g != nil && !g.closeAfterWrite.Swap(true) {
				ss.s.Logger.Warn("smtp connection closed", "client_ip", ss.ip.String(), "reason", fmt.Sprintf("%d refused recipients", maxRefusedRcpts))
			}
			return errMailRcptCap
		}
		if ss.cred == 0 && ss.tls() && ss.microsoft() {
			ss.setFrom(from)
			return nil
		}
		if err := ss.checkLogin(); err != nil {
			return err
		}
	}
	ss.setFrom(from)
	return nil
}

// setFrom keeps the MAIL FROM of a message. A journal address is a secret:
// logs show it redacted, like a recipient, and the envelope holds a
// well-formed one only by its hint. Any other address, also one that only
// starts with "journal-", goes into the envelope as received. LocalPart
// finds the address also in quotes, and when clean cut a long extension
// together with the "@".
func (ss *session) setFrom(from string) {
	ss.from = clean(from)
	ss.shownFrom = redact(ss.from)
	if local := jreport.LocalPart(ss.from); kindOf(local) == localJournal {
		_, domain := splitAddress(ss.from)
		ss.shownFrom = redact(local + "@" + domain)
		ss.from = ss.shownFrom
	}
}

func (ss *session) checkLogin() error {
	if !ss.tls() {
		return ss.refuseMail("STARTTLS required", "no_tls")
	}
	if ss.cred == 0 {
		return ss.refuseMail("authentication required", "no_auth")
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	err := ss.s.logins.SMTPCredentialUsable(ctx, ss.cred, ss.s.Now())
	if reason := loginRefusal(err); reason != "" {
		return ss.refuseMail("authentication required", reason)
	}
	if err != nil {
		ss.s.Logger.Error("smtp login check failed", "client_ip", ss.ip.String(), "credential_id", ss.cred, "err", err)
		return tempFail()
	}
	return nil
}

func (ss *session) refuseMail(msg, reason string) error {
	if ss.refused() {
		ss.s.Logger.Warn("smtp mail refused", "code", 451, "client_ip", ss.ip.String(), "reason", reason)
	}
	return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: msg}
}

// errMailRefused answers MAIL on a connection that is being closed.
var errMailRefused = &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "authentication required"}

// refused counts a refused AUTH or MAIL of the connection and reports
// whether to log it. The refusal that reaches the limit closes the
// connection once its answer is written; commands the client pipelined
// behind it are answered without a log line or a lookup.
func (ss *session) refused() bool {
	g := ss.gate()
	if g == nil {
		return true
	}
	n := int(g.refusals.Add(1))
	if n == ss.s.refusalLimit {
		g.closeAfterWrite.Store(true)
		ss.s.Logger.Warn("smtp connection closed", "client_ip", ss.ip.String(), "reason", fmt.Sprintf("%d refused commands", n))
	}
	return n <= ss.s.refusalLimit
}

// closing reports whether the connection reached the refusal limit.
func (ss *session) closing() bool {
	g := ss.gate()
	return g != nil && int(g.refusals.Load()) >= ss.s.refusalLimit
}

// gate is the connection's gatedConn, also below TLS; nil without one.
func (ss *session) gate() *gatedConn {
	if ss.conn == nil {
		return nil
	}
	return gated(ss.conn.Conn())
}

// errRcptCap defers every further recipient of a connection with
// maxRefusedRcpts refused ones; those accepted before still get the message.
var errRcptCap = &smtp.SMTPError{Code: 452, EnhancedCode: smtp.EnhancedCode{4, 5, 3}, Message: "too many refused recipients, try again later"}

// errMailRcptCap answers the next MAIL of such a connection.
var errMailRcptCap = &smtp.SMTPError{Code: 421, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "too many refused recipients, try again later"}

func (ss *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	to = clean(to)
	rc, err := ss.checkRcpt(to)
	if err != nil {
		var se *smtp.SMTPError
		if ss.s.Auth && errors.As(err, &se) && se.Code == 550 {
			ss.refusedRcpts++
		}
		return err
	}
	ss.rcpts = append(ss.rcpts, rc)
	ss.raw = append(ss.raw, redact(to))
	return nil
}

// checkRcpt decides a RCPT TO (cleaned), in this order:
//
//	a. with Auth, TLS and a login again (Mail checked them): 451 4.7.0;
//	   without a login, a client in MicrosoftNetworks goes on to the
//	   journal path instead (journalRcpt)
//	a1. with Auth, the connection had maxRefusedRcpts recipients refused
//	   with 550: 452 4.5.3, without a lookup
//	a2. with a login, a well-formed journal address: 451 4.7.1, a login
//	   hands over mail only for its addresses
//	b. no smtp account receives for the address, or it was removed:
//	   550 5.1.1
//	c. with Auth, the address belongs to another smtp account than the
//	   login: 451 4.7.1, so that a message for two accounts stays queued
//	   for the other account's login instead of losing that copy
//	d. the account is disabled: 451 4.2.1
//	e. the account's group or the instance is at overflow, or the disk
//	   at its reserve (#397): 452 4.3.1, for this recipient only; from
//	   full on it is accepted with a warning in the log. Never a 5xx,
//	   which mail servers take as permanent and drop a BCC copy for. With
//	   Auth a transaction holds one account, so this defers all of it.
func (ss *session) checkRcpt(to string) (recipient, error) {
	if ss.s.Auth && (!ss.tls() || ss.cred == 0 && !ss.microsoft()) {
		ss.s.Logger.Warn("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(), "reason", "no_auth")
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "authentication required"}
	}
	if ss.refusedRcpts >= maxRefusedRcpts {
		if !ss.rcptCapLogged {
			ss.rcptCapLogged = true
			ss.s.Logger.Warn("smtp recipient deferred", "code", 452, "client_ip", ss.ip.String(),
				"reason", fmt.Sprintf("more than %d refused recipients on this connection", maxRefusedRcpts))
		}
		return recipient{}, errRcptCap
	}
	base, original := Decode(to)
	// A journal address is never logged: shown is the form logs use.
	shown := redact(to)
	if ss.s.Auth && ss.cred == 0 {
		return ss.journalRcpt(base, shown)
	}
	if local, _ := splitAddress(base); ss.s.Auth && kindOf(local) == localJournal {
		ss.s.Logger.Error("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(), "recipient", shown,
			"reason", "a journal address takes no login", "login_account_id", ss.account)
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 1},
			Message: "not accepted with this login, try again later"}
	}
	addr, err := store.NormalizeSMTPAddress(base)
	if err != nil {
		return recipient{}, ss.refuse(550, smtp.EnhancedCode{5, 1, 1}, "no such address", []string{shown}, "invalid address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	route, err := ss.s.Store.LookupSMTPAddress(ctx, addr)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && route.Removed:
		return recipient{}, ss.refuse(550, smtp.EnhancedCode{5, 1, 1}, "no such address", []string{shown}, "no smtp account receives for "+redact(addr))
	case err != nil:
		ss.s.Logger.Error("smtp lookup failed", "client_ip", ss.ip.String(), "recipient", shown, "err", err)
		return recipient{}, tempFail()
	case ss.s.Auth && route.AccountID != ss.account:
		// Error: Postfix keeps the copy until maximal_queue_lifetime and
		// then drops it. Never the address: only the operator's log.
		ss.s.Logger.Error("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(),
			"reason", "the address belongs to another smtp account than the login",
			"login_account_id", ss.account, "recipient_account_id", route.AccountID)
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 1},
			Message: "not accepted with this login, try again later"}
	case !route.Enabled:
		ss.s.Logger.Warn("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(), "sender", ss.shownFrom,
			"recipient", shown, "reason", "the smtp account is disabled")
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 2, 1}, Message: "mailbox disabled, try again later"}
	}
	if err := ss.checkStorage(route.AccountID, route.GroupID, shown); err != nil {
		return recipient{}, err
	}
	return recipient{account: route.AccountID, original: original, group: route.GroupID}, nil
}

// checkStorage is step e of checkRcpt (#397): the state is in memory; the
// group came with the lookup.
func (ss *session) checkStorage(account int64, group *int64, shown string) error {
	switch st := ss.s.Storage.State(group); {
	case st.Deferred():
		ss.s.storageDeferrals.Add(1)
		ss.s.storageLog.note(ss.s.Logger, ss.s.Now(), "deferred", group, st, "smtp recipient deferred",
			"code", 452, "client_ip", ss.ip.String(), "sender", ss.shownFrom, "recipient", shown,
			"account_id", account, "group_id", group, "reason", "storage", "state", st.String())
		return errStorage
	case st.Paused():
		ss.s.storageLog.note(ss.s.Logger, ss.s.Now(), "accepted", group, st, "smtp recipient accepted above the storage quota",
			"client_ip", ss.ip.String(), "account_id", account, "group_id", group, "state", st.String())
	default:
		ss.s.storageLog.reset(group)
	}
	return nil
}

// StorageDeferrals returns how many recipients the server deferred for
// storage since it started (/api/metrics).
func (s *Server) StorageDeferrals() uint64 { return s.storageDeferrals.Load() }

// deferRecipients counts the recipients of an account deferred at DATA.
func (ss *session) deferRecipients(account int64) {
	for _, rc := range ss.rcpts {
		if rc.account == account {
			ss.s.storageDeferrals.Add(1)
		}
	}
}

// errStorage defers a recipient or a message at a storage limit.
var errStorage = &smtp.SMTPError{Code: 452, EnhancedCode: smtp.EnhancedCode{4, 3, 1}, Message: "insufficient system storage, try again later"}

// storageDeferred returns the accounts of the transaction whose mail is
// deferred now (#397): the gate is asked again at DATA, since the state
// may have changed after RCPT.
func (ss *session) storageDeferred(accounts []int64) map[int64]bool {
	out := map[int64]bool{}
	for _, a := range accounts {
		if ss.s.Storage.State(ss.groupOf(a)).Deferred() {
			out[a] = true
		}
	}
	return out
}

// groupOf is the group of an accepted recipient's account.
func (ss *session) groupOf(account int64) *int64 {
	for _, rc := range ss.rcpts {
		if rc.account == account {
			return rc.group
		}
	}
	return nil
}

func (ss *session) Data(r io.Reader) error {
	ss.s.inflight.Add(1)
	defer ss.s.inflight.Done()
	if ss.s.beforeData != nil {
		ss.s.beforeData()
	}
	log := ss.s.Logger.With("client_ip", ss.ip.String(), "sender", ss.shownFrom, "recipients", ss.raw)

	// The storage gate again, before anything is written (#397). go-smtp
	// has sent 354, so the client sends the body before any answer: when
	// every account is deferred, the body is dropped unread and nothing
	// reaches the disk.
	accounts := ss.accounts()
	deferred := ss.storageDeferred(accounts)
	if len(deferred) > 0 && len(deferred) == len(accounts) {
		for _, a := range accounts {
			ss.deferRecipients(a)
			g := ss.groupOf(a)
			st := ss.s.Storage.State(g)
			ss.s.storageLog.note(ss.s.Logger, ss.s.Now(), "deferred", g, st, "smtp message deferred",
				"code", 452, "client_ip", ss.ip.String(), "sender", ss.shownFrom, "account_id", a, "group_id", g,
				"reason", "storage", "state", st.String())
		}
		return errStorage
	}

	// The store lookup runs as soon as the hash is known, once DATA is
	// complete (archive.PutForEach, #35), for the accounts that get the
	// message, bounded by storeTimeout of its own: the file is stored once
	// per message store involved.
	var (
		lookups []*store.Lookup
		target  []int64
	)
	for _, a := range accounts {
		if !deferred[a] {
			lookups = append(lookups, ss.s.Store.NewLookup(a))
			target = append(target, a)
		}
	}
	// A journal transaction stores the original from the report
	// (jreport), with the report's envelope.
	var report *jreport.Report
	if ss.jaccount != 0 {
		var err error
		report, r, err = jreport.Unwrap(r)
		if err != nil {
			return ss.dataError(log, err)
		}
	}
	lookupCtx, lookupCancel := context.WithTimeout(context.Background(), storeTimeout)
	stored, err := archive.PutForEach(lookupCtx, ss.s.Blobs, r, lookups)
	lookupCancel()
	if err != nil {
		return ss.dataError(log, err)
	}
	ss.logReport(log, report)
	// The message is parsed once, when a recipient's store does not hold
	// it; each recipient's metadata names its own copy.
	full := false
	for _, st := range stored {
		full = full || st.Find == nil || !st.Find.Known
	}
	parsed, err := archive.BuildMeta(ss.s.Blobs, stored[0], full)
	if err != nil {
		log.Error("smtp message not stored", "code", 451, "err", err)
		return tempFail()
	}
	// Checked against the search index once, before the copies per account.
	fitCtx, fitCancel := context.WithTimeout(context.Background(), storeTimeout)
	err = ss.s.Store.FitBody(fitCtx, &parsed)
	fitCancel()
	if err != nil {
		log.Error("smtp message not stored", "code", 451, "err", err)
		return tempFail()
	}
	metaOf := map[int64]store.MessageMeta{}
	fileOf := map[int64]blobstore.Blob{}
	for i, a := range target {
		m := parsed
		m.StoredPath, m.Lookup = stored[i].Blob.Path, stored[i].Find
		m.Known = stored[i].Find != nil && stored[i].Find.Known
		metaOf[a], fileOf[a] = m, stored[i].Blob
	}
	blob := stored[0].Blob
	env := store.Envelope{
		MailFrom: ss.from, ReceivedAt: ss.s.Now(), ClientIP: ss.ip, HELO: clean(ss.conn.Hostname()),
	}
	if report != nil && report.Recognized && (report.Sender != "" || report.NullSender) {
		env.MailFrom = report.Sender
	}
	// With Auth, checkRcpt accepted only the login's account, or the
	// journal addresses' one; store for no other.
	owner := ss.account
	if ss.cred == 0 {
		owner = ss.jaccount
	}
	if ss.s.Auth && slices.ContainsFunc(accounts, func(a int64) bool { return a != owner }) {
		log.Error("smtp message not stored", "code", 451, "reason", "a recipient of another smtp account than the login")
		return tempFail()
	}
	// One transaction per account; 250 only after all of them committed.
	// A retry after a partial failure merges into what was stored. An
	// account deferred for storage gets nothing now; the 452 at the end
	// makes the mail server retry, and the retry merges as well.
	ctx, cancel := context.WithTimeout(context.Background(), ss.s.saveFor)
	defer cancel()
	served := map[int64]bool{} // the stores that hold the message by now
	for _, account := range accounts {
		if deferred[account] {
			ss.deferRecipients(account)
			g := ss.groupOf(account)
			st := ss.s.Storage.State(g)
			ss.s.storageLog.note(ss.s.Logger, ss.s.Now(), "deferred", g, st, "smtp message deferred",
				"code", 452, "client_ip", ss.ip.String(), "sender", ss.shownFrom, "account_id", account, "group_id", g,
				"reason", "storage", "state", st.String())
			continue
		}
		env.RcptTo = env.RcptTo[:0]
		for _, rc := range ss.rcpts {
			if rc.account == account && !rc.journal {
				env.RcptTo = append(env.RcptTo, rc.original)
			}
		}
		if report != nil {
			// The report's recipients; none for a message stored as
			// received. Never the journal address.
			env.RcptTo = append(env.RcptTo, report.Recipients...)
		}
		// The save refuses the message if the account's store changed
		// since its lookup (store.ErrStoreChanged): 451, and the retry
		// looks up again.
		m, file := metaOf[account], fileOf[account]
		m.Known = m.Known || m.Lookup != nil && served[m.Lookup.Row]
		accountCtx, accountCancel := context.WithTimeout(ctx, storeTimeout)
		res, err := ss.s.receive(accountCtx, account, m, env, func() bool { return ss.s.Blobs.ExistsIn(file.Store, file.SHA256) })
		accountCancel()
		if err != nil {
			log.Error("smtp message not stored", "code", 451, "account_id", account, "err", err)
			return tempFail()
		}
		if res.Skipped {
			// 250 all the same: a 5xx would make the mail server drop it
			// silently anyway, and a 4xx would retry it for days.
			log.Info("smtp message deleted by retention, not archived again", "account_id", account, "sha256", blob.SHA256)
			continue
		}
		if m.Lookup != nil {
			served[m.Lookup.Row] = true
		}
		log.Info("smtp message received", "account_id", account, "uid", res.UID, "size", blob.Size,
			"new_location", res.New, "added_recipients", res.AddedRecipients)
	}
	if len(deferred) > 0 {
		return errStorage
	}
	return nil
}

// dataError answers a failure to read or write the message.
func (ss *session) dataError(log *slog.Logger, err error) error {
	switch {
	case errors.Is(err, smtp.ErrDataTooLarge):
		log.Error("smtp message refused", "code", 552, "reason", fmt.Sprintf("larger than %d bytes", ss.s.MaxSize))
		return smtp.ErrDataTooLarge
	case errors.Is(err, smtp.ErrTooLongLine):
		log.Error("smtp message not stored", "code", 451, "reason", fmt.Sprintf("a line is longer than %d bytes", maxLineLength))
	default:
		log.Error("smtp message not stored", "code", 451, "err", err)
	}
	return tempFail()
}

// logReport logs what the unwrap of a journal report left out.
func (ss *session) logReport(log *slog.Logger, rep *jreport.Report) {
	switch {
	case rep == nil:
	case !rep.Recognized:
		log.Warn("smtp journal report not recognized, stored as received", "account_id", ss.jaccount, "reason", rep.Reason)
	default:
		if rep.Dropped > 0 {
			log.Warn("smtp journal report recipients left out", "account_id", ss.jaccount, "count", rep.Dropped,
				"kept", len(rep.Recipients), "reason", fmt.Sprintf("more than %d recipients", jreport.MaxRecipients))
		}
		if rep.FieldsCut {
			log.Warn("smtp journal report recipients left out", "account_id", ss.jaccount,
				"reason", fmt.Sprintf("the field part is longer than %d bytes", jreport.MaxFieldBytes), "kept", len(rep.Recipients))
		}
	}
}

// accounts lists the accepted recipients' accounts in order.
func (ss *session) accounts() []int64 {
	var out []int64
	for _, rc := range ss.rcpts {
		seen := false
		for _, a := range out {
			seen = seen || a == rc.account
		}
		if !seen {
			out = append(out, rc.account)
		}
	}
	return out
}

// refuse logs a refused recipient; rcpts are redacted (redact).
func (ss *session) refuse(code int, enh smtp.EnhancedCode, msg string, rcpts []string, reason string) error {
	ss.s.Logger.Error("smtp recipient refused", "code", code, "client_ip", ss.ip.String(), "sender", ss.shownFrom,
		"recipients", rcpts, "reason", reason)
	return &smtp.SMTPError{Code: code, EnhancedCode: enh, Message: msg}
}

func tempFail() error {
	return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "temporary failure, try again later"}
}

// clean drops control characters and bounds the length of a value from
// the client before it is logged or stored.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > 512 {
		s = strings.ToValidUTF8(s[:512], "")
	}
	return s
}

// slogPrinter adapts go-smtp's error log.
type slogPrinter struct{ log *slog.Logger }

func (p slogPrinter) Printf(format string, v ...any) {
	p.log.Warn("smtp: " + fmt.Sprintf(format, v...))
}

func (p slogPrinter) Println(v ...any) {
	p.log.Warn("smtp: " + strings.TrimSuffix(fmt.Sprintln(v...), "\n"))
}
