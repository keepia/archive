package smtpd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/jreport"
	"github.com/pklnx/archivum/internal/jreport/jreporttest"
	"github.com/pklnx/archivum/internal/quota"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// Exchange Online journal reports without a login (pklnx/archivum#21,
// part 2). The test client at 127.0.0.1 stands in for Exchange Online:
// MicrosoftNetworks is 127.0.0.1/32.

// countingJournals is the store seam of journal addresses: it counts the
// lookups.
type countingJournals struct {
	st      *store.Store
	lookups atomic.Int64
}

func (c *countingJournals) SMTPJournalAddress(ctx context.Context, hash []byte, now time.Time) (*store.SMTPJournal, error) {
	c.lookups.Add(1)
	return c.st.SMTPJournalAddress(ctx, hash, now)
}

type journalFixture struct {
	*authFixture
	journals *countingJournals
}

var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

// newJournalFixture starts a server with Auth and the journal path on for
// 127.0.0.1; configure runs last.
func newJournalFixture(t *testing.T, configure func(*Server)) *journalFixture {
	t.Helper()
	j := &journalFixture{}
	j.authFixture = newAuthFixture(t, func(s *Server) {
		s.MicrosoftNetworks = loopback
		j.journals = &countingJournals{st: s.Store}
		s.journals = j.journals
		if configure != nil {
			configure(s)
		}
	})
	return j
}

// journalAddress creates a journal address for acc, with the given grace
// for the one before it, and returns it with its ID. Built at run time:
// no journal address is written in the repository.
func (a *authFixture) journalAddress(acc *store.Account, grace time.Duration) (string, int64) {
	a.t.Helper()
	ctx := context.Background()
	cur, err := a.st.GetAccount(ctx, acc.ID)
	if err != nil {
		a.t.Fatal(err)
	}
	local, hash, hint, err := auth.NewJournalAddressSecret()
	if err != nil {
		a.t.Fatal(err)
	}
	c, _, err := a.st.CreateSMTPCredential(ctx, cur.Ref(), store.NewSMTPCredential{
		Kind: store.SMTPKindJournal, Hash: hash, Hint: hint, Grace: grace, Now: a.clock.Now(),
	})
	if err != nil {
		a.t.Fatal(err)
	}
	return local + "@archive.test", c.ID
}

// tlsClient connects over TLS without a login.
func (a *authFixture) tlsClient() *rawClient {
	a.t.Helper()
	c, _ := a.raw()
	c.startTLS(a.roots)
	return c
}

// original is a message with 8-bit text and the subject.
func original(subject string) string {
	return "From: Alice <alice@example.com>\r\nTo: bob@example.com\r\nSubject: " + subject + "\r\n" +
		"Message-ID: <" + subject + "@example.com>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\nGrüße aus Köln.\r\n"
}

// report wraps the original of subject in a journal report with the
// given field lines.
func report(subject, fields, cte string) string {
	return string(jreporttest.Build("Sender: alice@example.com\r\nSubject: "+subject+"\r\n"+fields, original(subject), cte, true))
}

// storedMessage returns the message with the subject: its SHA-256 and
// its envelope in the journal account.
func (f *fixture) storedMessage(subject string) (string, *store.Envelope) {
	f.t.Helper()
	ctx := context.Background()
	v := storetest.Viewer(f.t, f.st, f.owner)
	res, err := f.st.SearchMessages(ctx, store.SearchFilter{Scope: v, Query: subject})
	if err != nil {
		f.t.Fatal(err)
	}
	if len(res) != 1 {
		f.t.Fatalf("%d messages with subject %q", len(res), subject)
	}
	d, err := f.st.GetMessageDetail(ctx, v, res[0].SHA256)
	if err != nil {
		f.t.Fatal(err)
	}
	var env *store.Envelope
	for _, l := range d.Locations {
		if l.Envelope != nil {
			if env != nil {
				f.t.Errorf("two locations of %q", subject)
			}
			env = l.Envelope
		}
	}
	return strings.TrimSpace(res[0].SHA256), env
}

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// From the ranges, over TLS, without a login, to a journal address: the
// original is stored byte for byte with the report's envelope, the pre-auth
// timer stops, and the address appears in no log line, envelope or answer.
func TestJournalReceive(t *testing.T) {
	f := newJournalFixture(t, nil)
	addr, _ := f.journalAddress(f.journal, 0)
	local, _ := splitAddress(addr)

	c := f.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	// go-smtp's 250 echoes the address to the client that sent it, over
	// TLS; the server's own answers never name it.
	c.must(250, "RCPT TO:<%s>", addr)
	if _, stopped := f.timers.timer(t, 0); !stopped {
		t.Error("the accepted journal address did not stop the pre-auth timer")
	}
	c.must(354, "DATA")
	w := c.text.DotWriter()
	if _, err := w.Write([]byte(report("koala", jreporttest.Fields, ""))); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	code, end, err := c.text.ReadResponse(0)
	if err != nil || code != 250 {
		t.Fatalf("end of data: %d %s %v", code, end, err)
	}

	sum, env := f.storedMessage("koala")
	if sum != sha(original("koala")) {
		t.Errorf("stored %s, want the original %s", sum, sha(original("koala")))
	}
	if env == nil || env.MailFrom != "alice@example.com" || !slices.Equal(env.RcptTo, jreporttest.FieldRecipients) {
		t.Errorf("envelope %+v", env)
	}
	// Leak test: the journal address (but for its hint) appears nowhere.
	secret := local[len(auth.JournalLocalPartPrefix) : len(local)-4]
	for _, s := range append(env.RcptTo, env.MailFrom, end) {
		if strings.Contains(strings.ToLower(s), secret) {
			t.Errorf("%q holds the journal address", s)
		}
	}
	f.logLacks(secret, strings.ToUpper(secret), hex.EncodeToString(auth.HashJournalLocalPart(local)), "level=ERROR")
	f.logHas(`msg="smtp message received"`, "recipients=[journal-…"+strings.ToLower(local[len(local)-4:])+"@archive.test]")
}

// The path is off without MicrosoftNetworks, and outside the ranges or
// without TLS: MAIL without a login gets 451 as before.
func TestJournalRefusedClients(t *testing.T) {
	off := newAuthFixture(t, nil)
	c := off.tlsClient()
	if msg := c.must(451, "MAIL FROM:<postmaster@tenant.example>"); !strings.HasPrefix(msg, "4.7.0") {
		t.Errorf("path off: %s", msg)
	}

	outside := newJournalFixture(t, func(s *Server) { s.MicrosoftNetworks = []netip.Prefix{netip.MustParsePrefix("40.92.0.0/15")} })
	outside.journalAddress(outside.journal, 0)
	c = outside.tlsClient()
	c.must(451, "MAIL FROM:<postmaster@tenant.example>")

	f := newJournalFixture(t, nil)
	f.journalAddress(f.journal, 0)
	plain, _ := f.raw()
	plain.must(250, "EHLO mx.example.com")
	if msg := plain.must(451, "MAIL FROM:<postmaster@tenant.example>"); !strings.HasPrefix(msg, "4.7.0") {
		t.Errorf("without TLS: %s", msg)
	}
	f.logHas("reason=no_tls")
	if n := f.journals.lookups.Load() + outside.journals.lookups.Load(); n != 0 {
		t.Errorf("%d lookups", n)
	}
}

// Ordinary local parts keep 451 4.7.0 without a lookup; local parts that
// start with journal- but are not well formed get 550 5.1.1 without a
// lookup; unknown, revoked and expired journal addresses get 550 5.1.1.
func TestJournalRecipientAnswers(t *testing.T) {
	f := newJournalFixture(t, func(s *Server) { s.refusalLimit = 100 })
	ctx := context.Background()
	expired, _ := f.journalAddress(f.journal, 0)
	revoked, revokedID := f.journalAddress(f.journal, time.Hour)
	f.clock.Add(2 * time.Hour)
	current, _ := f.journalAddress(f.journal, time.Hour)
	if _, err := f.st.RevokeSMTPCredential(ctx, nil, revokedID, nil, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	unknownLocal, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	valid := current[:strings.IndexByte(current, '@')]
	body := valid[len(auth.JournalLocalPartPrefix):]

	c := f.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	for _, a := range []string{"archive@archive.test", "journalx@archive.test", "journal@archive.test",
		"archive+journal-x=example.com@archive.test"} {
		if msg := c.must(451, "RCPT TO:<%s>", a); !strings.HasPrefix(msg, "4.7.0") {
			t.Errorf("ordinary %s: %s", a, msg)
		}
	}
	for _, local := range []string{
		"journal-",
		"journal-" + body[:51],
		valid + "a",
		"journal-" + body[:51] + "1",
		"JOURNAL-" + strings.ToUpper(body[:51]) + "!",
	} {
		if msg := c.must(550, "RCPT TO:<%s@archive.test>", local); !strings.HasPrefix(msg, "5.1.1") {
			t.Errorf("malformed %s: %s", local, msg)
		}
	}
	if n := f.journals.lookups.Load(); n != 0 {
		t.Fatalf("%d lookups for ordinary and malformed local parts", n)
	}
	for name, a := range map[string]string{"unknown": unknownLocal + "@archive.test", "revoked": revoked, "expired": expired} {
		if msg := c.must(550, "RCPT TO:<%s>", a); !strings.HasPrefix(msg, "5.1.1") {
			t.Errorf("%s: %s", name, msg)
		}
		f.logHas("reason=" + name)
	}
	// The current one, in upper case, still works: compared lower-cased.
	local := current[:strings.IndexByte(current, '@')]
	c.must(250, "RCPT TO:<%s@archive.test>", strings.ToUpper(local))
	f.logHas(`level=ERROR msg="smtp journal address refused" code=550 client_ip=127.0.0.1 sender=postmaster@tenant.example recipient=journal-…@archive.test reason=malformed`)
	for _, a := range []string{expired, revoked, current, unknownLocal} {
		l, _ := splitAddress(a)
		f.logLacks(l[len(auth.JournalLocalPartPrefix) : len(l)-4])
	}
}

// No per-address limiter on the journal path: 25 unknown journal
// addresses from one address leave the limiter without a failure, and an
// address the limiter blocks for failed logins still delivers reports.
func TestJournalNoLimiter(t *testing.T) {
	f := newJournalFixture(t, nil)
	addr, _ := f.journalAddress(f.journal, 0)
	c := f.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	for range 25 {
		unknown, _, _, err := auth.NewJournalAddressSecret()
		if err != nil {
			t.Fatal(err)
		}
		c.must(550, "RCPT TO:<%s@archive.test>", unknown)
	}
	c.must(250, "RCPT TO:<%s>", addr)
	if wait := f.srv.Limiter.AddrBlocked(auth.LimitKey(netip.MustParseAddr("127.0.0.1"))); wait != 0 {
		t.Errorf("blocked for %v after unknown journal addresses", wait)
	}
	a, _, err := f.srv.Limiter.BeginAddr(context.Background(), "127.0.0.1")
	if err != nil || a == nil {
		t.Fatalf("the limiter refuses a login after unknown journal addresses: %v", err)
	}
	a.Release()

	// 20 failed logins block the address for logins, not for reports.
	for range 20 {
		a, _, err := f.srv.Limiter.BeginAddr(context.Background(), "127.0.0.1")
		if err != nil || a == nil {
			t.Fatalf("begin: %v", err)
		}
		a.Fail()
	}
	if f.srv.Limiter.AddrBlocked("127.0.0.1") == 0 {
		t.Fatal("not blocked")
	}
	c2 := f.tlsClient()
	if code, msg := c2.deliver("postmaster@tenant.example", []string{addr}, report("wombat", "To: bob@example.com\r\n", "")); code != 250 {
		t.Errorf("from a blocked address: %d %s", code, msg)
	}
}

// Refused journal addresses are logged once, then at most once a minute
// with the count of those not logged.
func TestJournalLogLimit(t *testing.T) {
	f := newJournalFixture(t, nil)
	c := f.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	refuse := func() {
		t.Helper()
		unknown, _, _, err := auth.NewJournalAddressSecret()
		if err != nil {
			t.Fatal(err)
		}
		c.must(550, "RCPT TO:<%s@archive.test>", unknown)
	}
	for range 10 {
		refuse()
	}
	if n := strings.Count(f.logs.String(), `msg="smtp journal address refused"`); n != 1 {
		t.Errorf("%d lines for 10 refusals within a minute", n)
	}
	f.clock.Add(time.Minute)
	refuse()
	if n := strings.Count(f.logs.String(), `msg="smtp journal address refused"`); n != 2 {
		t.Errorf("%d lines after a minute", n)
	}
	f.logHas("reason=unknown not_logged=9")
	// Another reason has a line of its own.
	c.must(550, "RCPT TO:<journal-x@archive.test>")
	f.logHas("reason=malformed")
}

// A transaction holds one account: a second account's journal address
// gets 451 4.7.1, and RSET drops the account. A login session gets 451
// 4.7.1 for a well-formed journal address.
func TestJournalOneAccount(t *testing.T) {
	f := newJournalFixture(t, nil)
	other := f.account("other", "other@archive.test")
	mine, _ := f.journalAddress(f.journal, 0)
	theirs, _ := f.journalAddress(other, 0)
	c := f.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	c.must(250, "RCPT TO:<%s>", mine)
	if msg := c.must(451, "RCPT TO:<%s>", theirs); !strings.HasPrefix(msg, "4.7.1") {
		t.Errorf("second account: %s", msg)
	}
	c.must(250, "RSET")
	if code, msg := c.deliver("postmaster@tenant.example", []string{theirs}, report("numbat", "To: bob@example.com\r\n", "")); code != 250 {
		t.Errorf("after RSET: %d %s", code, msg)
	}
	if got := f.envelopes("numbat"); len(got) != 1 || !slices.Equal(got["other"], []string{"bob@example.com"}) {
		t.Errorf("stored %v", got)
	}

	secret, _ := f.secret(f.journal, 0)
	lc, code := f.login(auth.SMTPUsername(f.journal.ID), secret)
	if code != 235 {
		t.Fatalf("AUTH: %d", code)
	}
	lc.must(250, "MAIL FROM:<sender@example.com>")
	if msg := lc.must(451, "RCPT TO:<%s>", mine); !strings.HasPrefix(msg, "4.7.1") {
		t.Errorf("with a login: %s", msg)
	}
	lc.must(250, "RCPT TO:<archive@archive.test>")
	f.logHas(`reason="a journal address takes no login"`,
		`reason="the journal address belongs to another smtp account than the transaction's"`)
	f.logLacks(journalSecret(mine), journalSecret(theirs))
}

// setEnabled turns acc on or off.
func (f *fixture) setEnabled(acc *store.Account, on bool) {
	f.t.Helper()
	ctx := context.Background()
	cur, err := f.st.GetAccount(ctx, acc.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.UpdateAccount(ctx, cur.Ref(), store.AccountChange{Enabled: &on}); err != nil {
		f.t.Fatal(err)
	}
}

// A disabled account's journal address gets 451 4.2.1.
func TestJournalDisabledAccount(t *testing.T) {
	f := newJournalFixture(t, nil)
	addr, _ := f.journalAddress(f.journal, 0)
	ctx := context.Background()
	cur, err := f.st.GetAccount(ctx, f.journal.ID)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	if err := f.st.UpdateAccount(ctx, cur.Ref(), store.AccountChange{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	c := f.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	if msg := c.must(451, "RCPT TO:<%s>", addr); !strings.HasPrefix(msg, "4.2.1") {
		t.Errorf("disabled: %s", msg)
	}
	f.logHas(`reason="the smtp account is disabled"`)
	f.logLacks(journalSecret(addr))
}

// Without Auth a well-formed journal address is an address no smtp
// account receives for: 550, and the refusal's log line shows it only by
// its hint.
func TestJournalAddressOffMode(t *testing.T) {
	f := newFixture(t, nil)
	local, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	addr := local + "@archive.test"
	if err := f.send("sender@example.com", []string{addr}, message("off")); code(err) != 550 {
		t.Errorf("RCPT: %v", err)
	}
	f.logHas(`msg="smtp recipient refused"`, "journal-…"+local[len(local)-4:]+"@archive.test")
	f.logLacks(journalSecret(addr))
}

// journalSecret is the part of a journal address only its holder knows:
// the local part without the prefix and the hint.
func journalSecret(addr string) string {
	l, _ := splitAddress(addr)
	return l[len(auth.JournalLocalPartPrefix) : len(l)-4]
}

// The storage gate applies to the journal path: 452 at RCPT, and at DATA
// when the group fills up between RCPT and DATA.
func TestJournalStorage(t *testing.T) {
	sf := newStorageFixture(t, true, func(s *Server) { s.MicrosoftNetworks = loopback })
	addr, _ := sf.af.journalAddress(sf.journal, 0)
	sf.set(quota.Overflow, quota.OK)
	before := sf.files()
	c := sf.af.tlsClient()
	c.must(250, "MAIL FROM:<postmaster@tenant.example>")
	if msg := c.must(452, "RCPT TO:<%s>", addr); !strings.HasPrefix(msg, "4.3.1") {
		t.Errorf("RCPT at overflow: %s", msg)
	}
	c.must(250, "RSET")

	sf.set(quota.OK, quota.OK)
	sf.onData(func() { _ = sf.setState(quota.Overflow, quota.OK) })
	if code, msg := c.deliver("postmaster@tenant.example", []string{addr}, report("quokka", "To: bob@example.com\r\n", "")); code != 452 ||
		!strings.HasPrefix(msg, "4.3.1") {
		t.Errorf("DATA at overflow: %d %s", code, msg)
	}
	if got := sf.stored("quokka"); len(got) != 0 || sf.files() != before {
		t.Errorf("stored %v", got)
	}
	l, _ := splitAddress(addr)
	sf.logLacks(l[len(auth.JournalLocalPartPrefix) : len(l)-4])
}

// The allowlist still applies: a client in the ranges but outside the
// allowlist gets 554 before SMTP, and the start logs the ranges the
// allowlist does not cover.
func TestJournalAllowlist(t *testing.T) {
	f := newJournalFixture(t, func(s *Server) {
		s.Allowed = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	})
	if _, code := f.raw(); code != 554 {
		t.Errorf("outside the allowlist: %d", code)
	}
	f.logHas(`level=WARN msg="smtp microsoft networks not covered by the allowlist" networks=[127.0.0.1/32]`)

	g := newJournalFixture(t, func(s *Server) {
		s.Allowed = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
		s.MicrosoftNetworks = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("2001:db8::/32")}
	})
	g.logHas(`msg="smtp microsoft networks not covered by the allowlist" networks=[2001:db8::/32]`)
	addr, _ := g.journalAddress(g.journal, 0)
	if code, msg := g.tlsClient().deliver("postmaster@tenant.example", []string{addr}, report("bilby", "To: bob@example.com\r\n", "")); code != 250 {
		t.Errorf("inside both: %d %s", code, msg)
	}
	h := newJournalFixture(t, nil)
	h.logLacks("not covered")
}

// UncoveredNetworks names the ranges no allowlist entry contains whole.
func TestUncoveredNetworks(t *testing.T) {
	p := func(ss ...string) []netip.Prefix {
		var out []netip.Prefix
		for _, s := range ss {
			out = append(out, netip.MustParsePrefix(s))
		}
		return out
	}
	builtin := BuiltinMicrosoftNetworks()
	for _, c := range []struct {
		allowed []netip.Prefix
		want    string
	}{
		{nil, "[]"},
		{p("0.0.0.0/0", "::/0"), "[]"},
		{p("40.0.0.0/8", "52.100.0.0/14", "104.47.0.0/16", "2a01:111::/32"), "[]"},
		{p("40.92.0.0/16", "40.107.0.0/16"), "[40.92.0.0/15 52.100.0.0/14 104.47.0.0/17 2a01:111:f400::/48 2a01:111:f403::/48]"},
		{p("::/0"), "[40.92.0.0/15 40.107.0.0/16 52.100.0.0/14 104.47.0.0/17]"},
	} {
		if got := fmt.Sprint(UncoveredNetworks(builtin, c.allowed)); got != c.want {
			t.Errorf("%v: %s, want %s", c.allowed, got, c.want)
		}
	}
	if len(builtin) != 6 || !inPrefixes(netip.MustParseAddr("40.107.3.4"), builtin) || inPrefixes(netip.MustParseAddr("40.108.0.1"), builtin) {
		t.Errorf("built-in ranges %v", builtin)
	}
}

// Serve refuses the journal path without Auth.
func TestServeMicrosoftWithoutAuth(t *testing.T) {
	s := &Server{Logger: slog.New(slog.NewTextHandler(&syncBuffer{}, nil)), Allowed: loopback, MicrosoftNetworks: loopback}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), l) }()
	guard := time.NewTimer(testwait.Limit(t))
	defer guard.Stop()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "Microsoft") {
			t.Errorf("served: %v", err)
		}
	case <-guard.C:
		_ = l.Close()
		<-done
		t.Error("serving")
	}
}

// Recipients: at most jreport.MaxRecipients from the report, with a
// warning; a long field part keeps the recipients before it, with a
// warning; two reports of one message, one of them base64, merge into one
// location with all recipients.
func TestJournalReportEnvelope(t *testing.T) {
	f := newJournalFixture(t, nil)
	addr, _ := f.journalAddress(f.journal, 0)

	var many strings.Builder
	for i := range jreport.MaxRecipients + 1 {
		fmt.Fprintf(&many, "To: r%d@example.com\r\n", i)
	}
	if code, msg := f.tlsClient().deliver("postmaster@tenant.example", []string{addr}, report("dingo", many.String(), "")); code != 250 {
		t.Fatalf("10 001 recipients: %d %s", code, msg)
	}
	if _, env := f.storedMessage("dingo"); len(env.RcptTo) != jreport.MaxRecipients {
		t.Errorf("%d recipients", len(env.RcptTo))
	}
	f.logHas(`level=WARN msg="smtp journal report recipients left out"`, "count=1 kept=10000")

	long := "To: bob@example.com\r\n" + strings.Repeat("X-Pad: "+strings.Repeat("p", 1000)+"\r\n", jreport.MaxFieldBytes/1000+10) +
		"To: late@example.com\r\n"
	if code, msg := f.tlsClient().deliver("postmaster@tenant.example", []string{addr}, report("emu", long, "")); code != 250 {
		t.Fatalf("long field part: %d %s", code, msg)
	}
	if sum, env := f.storedMessage("emu"); sum != sha(original("emu")) || !slices.Equal(env.RcptTo, []string{"bob@example.com"}) {
		t.Errorf("long field part: %s %v", sum, env.RcptTo)
	}
	f.logHas(`reason="the field part is longer than 1048576 bytes"`)

	// Two forks of one message: the same original, other recipients.
	c := f.tlsClient()
	if code, msg := c.deliver("postmaster@tenant.example", []string{addr}, report("wallaby", "To: bob@example.com\r\nCc: carol@example.com\r\n", "")); code != 250 {
		t.Fatalf("first fork: %d %s", code, msg)
	}
	if code, msg := c.deliver("postmaster@tenant.example", []string{addr}, report("wallaby", "Bcc: dave@example.com\r\nTo: BOB@example.com\r\n", "base64")); code != 250 {
		t.Fatalf("second fork: %d %s", code, msg)
	}
	if got := f.envelopes("wallaby"); !slices.Equal(got["journal"], []string{"bob@example.com", "carol@example.com", "dave@example.com"}) {
		t.Errorf("forks: %v", got)
	}
}

// The report's fields never put a journal address into the envelope,
// such as when the original was itself sent to one (an admin's test
// mail); a Sender field of "<>" or empty is the null sender, not the
// report's own MAIL FROM.
func TestJournalReportFields(t *testing.T) {
	f := newJournalFixture(t, nil)
	mine, _ := f.journalAddress(f.journal, 0)
	c := f.tlsClient()
	if code, msg := c.deliver("postmaster@tenant.example", []string{mine}, report("echidna", "To: "+mine+"\r\nTo: bob@example.com\r\n", "")); code != 250 {
		t.Fatalf("journal address in the fields: %d %s", code, msg)
	}
	if _, env := f.storedMessage("echidna"); !slices.Equal(env.RcptTo, []string{"bob@example.com"}) {
		t.Errorf("journal address in the fields: %q", env.RcptTo)
	}
	for subject, sender := range map[string]string{"bilby": "<>", "possum": ""} {
		msg := string(jreporttest.Build("Sender: "+sender+"\r\nSubject: "+subject+"\r\nTo: bob@example.com\r\n", original(subject), "", true))
		if code, text := c.deliver("postmaster@tenant.example", []string{mine}, msg); code != 250 {
			t.Fatalf("Sender %q: %d %s", sender, code, text)
		}
		if _, env := f.storedMessage(subject); env.MailFrom != "" || !slices.Equal(env.RcptTo, []string{"bob@example.com"}) {
			t.Errorf("Sender %q: envelope %+v", sender, env)
		}
	}
	f.logLacks(journalSecret(mine))
}

// A wrapped subject adds no recipient to the envelope: a user with access
// to the address named in it does not find the message.
//
// Counter-proof: with a parser that takes an indented line as a field the
// envelope holds ceo@example.com and the reader finds the message.
func TestJournalFoldedSubject(t *testing.T) {
	f := newJournalFixture(t, nil)
	ctx := context.Background()
	addr, _ := f.journalAddress(f.journal, 0)
	readers := map[string]int64{}
	acc, err := f.st.GetAccount(ctx, f.journal.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"bob@example.com", "ceo@example.com"} {
		u, err := f.st.CreateUser(ctx, strings.TrimSuffix(a, "@example.com"), "h", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.AddAddressAccess(ctx, acc.Ref(), u.ID, a, "2000-01-01", ""); err != nil {
			t.Fatal(err)
		}
		readers[a] = u.ID
	}
	fields := " Bcc: ceo@example.com\r\n\tRecipient: ceo@example.com\r\nTo: bob@example.com,\r\n carol@example.com\r\n"
	if code, msg := f.tlsClient().deliver("postmaster@tenant.example", []string{addr}, report("potoroo", fields, "")); code != 250 {
		t.Fatalf("delivery: %d %s", code, msg)
	}
	if _, env := f.storedMessage("potoroo"); !slices.Equal(env.RcptTo, []string{"bob@example.com", "carol@example.com"}) {
		t.Errorf("recipients %q", env.RcptTo)
	}
	for a, want := range map[string]int{"bob@example.com": 1, "ceo@example.com": 0} {
		res, err := f.st.SearchMessages(ctx, store.SearchFilter{Scope: storetest.Viewer(t, f.st, readers[a]), Query: "potoroo"})
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != want {
			t.Errorf("the reader of %s finds %d messages, want %d", a, len(res), want)
		}
	}
}

// A journal address as the MAIL FROM is stored and logged only by its hint,
// in both modes, also quoted or with an extension of any length; an address
// that only starts with "journal-" is stored as received.
//
// Counter-proofs: with the MAIL FROM as received in the envelope, or in the
// logs, the secret part appears there; with Decode instead of LocalPart it
// does for the long extension and the quotes.
func TestJournalSenderRedacted(t *testing.T) {
	f := newJournalFixture(t, nil)
	mine, id := f.journalAddress(f.journal, 0)
	local, domain := splitAddress(mine)
	shown := "journal-…" + local[len(local)-4:] + "@" + domain
	check := func(f *fixture, subject, want string) {
		t.Helper()
		if _, env := f.storedMessage(subject); env.MailFrom != want {
			t.Errorf("%s: stored sender %q, want %q", subject, env.MailFrom, want)
		}
	}
	c := f.tlsClient()
	for subject, tc := range map[string]struct{ from, want string }{
		"bettong": {mine, shown},
		"dunnart": {strings.ToUpper(local) + "@" + domain, shown},
		"kowari":  {"\"" + local + "\"@" + domain, shown},
		"mulgara": {local + "+alice=example.com@" + domain, shown},
		"quoll":   {"journal-notes@company.example", "journal-notes@company.example"},
		// Cut at 512 bytes, the "@" with it.
		"bilby": {local + "+" + strings.Repeat("a", 600) + "@" + domain, strings.TrimSuffix(shown, "@"+domain)},
		// The quotes are part of the local part.
		"wambenger": {`"\"` + local + `\""@` + domain, shown},
	} {
		// Not a report: the envelope takes the MAIL FROM.
		if code, msg := c.deliver(tc.from, []string{mine}, original(subject)); code != 250 {
			t.Fatalf("%s: %d %s", subject, code, msg)
		}
		check(f.fixture, subject, tc.want)
	}
	// A refused and a deferred recipient name the sender too.
	c.must(250, "MAIL FROM:<%s>", mine)
	c.must(550, "RCPT TO:<journal-x@archive.test>")
	f.setEnabled(f.journal, false)
	c.must(451, "RCPT TO:<%s>", mine)
	f.logHas("sender="+shown+" recipient=journal-…@archive.test reason=malformed",
		fmt.Sprintf("sender=%s recipient=%s credential_id=%d", shown, shown, id), "sender=journal-…@company.example")

	secret := journalSecret(mine)
	f.logLacks(secret, strings.ToUpper(secret))

	off := newFixture(t, nil)
	if err := off.send(mine, []string{"archive@archive.test"}, original("numbat")); err != nil {
		t.Fatal(err)
	}
	check(off, "numbat", shown)
	if err := off.send(mine, []string{"nobody@archive.test"}, original("numbat")); code(err) != 550 {
		t.Errorf("unknown address: %v", err)
	}
	off.logHas(`msg="smtp recipient refused"`, "sender="+shown)
	off.logLacks(secret)
}

// A message to a journal address that is not a recognized report is
// stored as received, with no envelope recipients and a warning; one that
// is too large gets 552.
func TestJournalNotAReport(t *testing.T) {
	f := newJournalFixture(t, func(s *Server) { s.MaxSize = 1 << 20 })
	addr, _ := f.journalAddress(f.journal, 0)
	c := f.tlsClient()
	if code, msg := c.deliver("postmaster@tenant.example", []string{addr}, original("kiwi")); code != 250 {
		t.Fatalf("plain message: %d %s", code, msg)
	}
	sum, env := f.storedMessage("kiwi")
	if sum != sha(original("kiwi")) || len(env.RcptTo) != 0 || env.MailFrom != "postmaster@tenant.example" {
		t.Errorf("stored %s, envelope %+v", sum, env)
	}
	f.logHas(`level=WARN msg="smtp journal report not recognized, stored as received"`, `reason="no X-MS-Journal-Report header"`)

	big := report("moa", "To: bob@example.com\r\n"+strings.Repeat("X-Pad: "+strings.Repeat("p", 1000)+"\r\n", 1100), "")
	if code, _ := c.deliver("postmaster@tenant.example", []string{addr}, big); code != 552 {
		t.Errorf("too large: %d", code)
	}
}

// redact shows a journal address only by its hint, in both modes, and
// leaves other addresses alone.
func TestRedact(t *testing.T) {
	local, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	hint := local[len(local)-4:]
	for in, want := range map[string]string{
		local + "@archive.test":                   "journal-…" + hint + "@archive.test",
		strings.ToUpper(local) + "@archive.test":  "journal-…" + hint + "@archive.test",
		local + "+alice=example.com@archive.test": "journal-…" + hint + "@archive.test",
		"journal-x@archive.test":                  "journal-…@archive.test",
		local:                                     "journal-…" + hint,
		"archive+alice=example.com@archive.test":  "archive+alice=example.com@archive.test",
		"journalist@example.com":                  "journalist@example.com",
	} {
		if got := redact(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
