package smtpd

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// The journal path (pklnx/archivum#21): with Auth and MicrosoftNetworks,
// a client in those ranges may, over TLS and without a login, hand over
// mail for a usable journal address. The transaction then holds that one
// account, like a login, until Reset. Nothing on this path calls the login
// limiter: Microsoft's addresses are shared by every Exchange Online
// tenant, so a count per address would let any tenant stop every other
// tenant's reports, and a journal address carries 256 random bits.
//
// Without a login, the local part of a recipient is sorted before any
// lookup:
//
//	ordinary: it does not start with "journal-" (case ignored): 451 4.7.0
//	          as before, without a lookup, so other senders still need a
//	          secret
//	malformed: it starts with "journal-" but is not one
//	          (auth.ValidJournalLocalPart): 550 5.1.1, without a lookup
//	well formed: one lookup by hash (store.SMTPJournalAddress)
//
// A journal address is never logged, stored or answered: logs name it as
// journal-…<hint>, its last 4 characters.

// journalStore is what the server asks the store about journal addresses.
type journalStore interface {
	SMTPJournalAddress(ctx context.Context, hash []byte, now time.Time) (*store.SMTPJournal, error)
}

// localKind sorts a local part for the journal path.
type localKind int

const (
	localOrdinary localKind = iota
	localMalformed
	localJournal
)

// splitAddress returns the local part and the domain of addr; the domain
// is empty without an "@".
func splitAddress(addr string) (local, domain string) {
	at := strings.LastIndexByte(addr, '@')
	if at < 0 {
		return addr, ""
	}
	return addr[:at], addr[at+1:]
}

// journalPrefixed tells whether local starts with "journal-", ASCII case
// ignored.
func journalPrefixed(local string) bool {
	p := auth.JournalLocalPartPrefix
	if len(local) < len(p) {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := local[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != p[i] {
			return false
		}
	}
	return true
}

func kindOf(local string) localKind {
	switch {
	case !journalPrefixed(local):
		return localOrdinary
	case auth.ValidJournalLocalPart(local):
		return localJournal
	}
	return localMalformed
}

// redact returns addr as logs may show it: an address whose local part
// starts with "journal-" becomes journal-…<last 4 characters>@domain (the
// hint) when it is well formed, journal-…@domain otherwise; any other
// address is returned as is. Applied to every sender and recipient the
// server logs, in both modes.
func redact(addr string) string {
	base, _ := Decode(addr)
	local, domain := splitAddress(base)
	if !journalPrefixed(local) {
		return addr
	}
	shown := auth.JournalLocalPartPrefix + "…"
	if kindOf(local) == localJournal {
		shown += strings.ToLower(local[len(local)-4:])
	}
	if domain != "" {
		shown += "@" + domain
	}
	return shown
}

// microsoft tells whether the client may use the journal path: Auth, the
// path turned on, and the client in its ranges.
func (ss *session) microsoft() bool {
	return ss.s.Auth && len(ss.s.MicrosoftNetworks) > 0 && inPrefixes(ss.ip, ss.s.MicrosoftNetworks)
}

// journalRcpt decides a RCPT TO without a login, over TLS, from
// Microsoft's ranges; base is the address without an extension and shown
// its redacted form. checkRcpt has checked the cap on refused recipients. In
// this order:
//
//	a. an ordinary local part: 451 4.7.0, as without the path
//	b. a malformed journal local part: 550 5.1.1
//	c. an unknown, revoked or expired journal address, or one of a
//	   removed account: 550 5.1.1, so that Exchange Online sends the
//	   report to the alternate journaling mailbox at once
//	d. a journal address of another account than the transaction's:
//	   451 4.7.1
//	e. a disabled account: 451 4.2.1
//	f. storage, as with a login: 452 4.3.1
//	g. the connection is being closed (gatedConn.authenticated): 451 4.3.0
func (ss *session) journalRcpt(base, shown string) (recipient, error) {
	local, _ := splitAddress(base)
	switch kindOf(local) {
	case localOrdinary:
		ss.s.Logger.Warn("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(), "reason", "no_auth")
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "authentication required"}
	case localMalformed:
		ss.s.journalLog.note(ss.s.Logger, ss.s.Now(), "malformed",
			"client_ip", ss.ip.String(), "sender", ss.shownFrom, "recipient", shown)
		return recipient{}, errNoSuchAddress
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	j, err := ss.s.journals.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(local), ss.s.Now())
	if reason := loginRefusal(err); reason != "" {
		attrs := []any{"client_ip", ss.ip.String(), "sender", ss.shownFrom, "recipient", shown}
		if j != nil {
			attrs = append(attrs, "credential_id", j.CredentialID, "account_id", j.AccountID)
		}
		ss.s.journalLog.note(ss.s.Logger, ss.s.Now(), reason, attrs...)
		return recipient{}, errNoSuchAddress
	}
	if err != nil {
		ss.s.Logger.Error("smtp journal lookup failed", "client_ip", ss.ip.String(), "recipient", shown, "err", err)
		return recipient{}, tempFail()
	}
	switch {
	case ss.jaccount != 0 && j.AccountID != ss.jaccount:
		ss.s.Logger.Error("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(), "recipient", shown,
			"reason", "the journal address belongs to another smtp account than the transaction's",
			"transaction_account_id", ss.jaccount, "recipient_account_id", j.AccountID, "credential_id", j.CredentialID)
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 1},
			Message: "one smtp account per transaction, try again later"}
	case !j.Enabled:
		ss.s.Logger.Warn("smtp recipient deferred", "code", 451, "client_ip", ss.ip.String(), "sender", ss.shownFrom,
			"recipient", shown, "credential_id", j.CredentialID, "reason", "the smtp account is disabled")
		return recipient{}, &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 2, 1}, Message: "mailbox disabled, try again later"}
	}
	if err := ss.checkStorage(j.AccountID, j.GroupID, shown); err != nil {
		return recipient{}, err
	}
	if g := ss.gate(); g != nil && !g.authenticated() {
		return recipient{}, tempFail()
	}
	ss.jaccount = j.AccountID
	return recipient{account: j.AccountID, group: j.GroupID, journal: true}, nil
}

// errNoSuchAddress refuses a recipient no smtp account receives for.
var errNoSuchAddress = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "no such address"}

// journalLogEvery is how often refused journal addresses of one reason
// are logged after the first.
const journalLogEvery = time.Minute

// journalLog rate-limits the log lines of refused journal addresses: per
// reason, the first is logged, then at most one a minute, which counts
// the refusals not logged since the line before. Exchange Online delivers
// to any address a tenant's user names, so these lines are the client's
// to cause.
type journalLog struct {
	mu   sync.Mutex
	seen map[string]*journalLogEntry
}

type journalLogEntry struct {
	last    time.Time
	skipped int
}

// note logs one refusal of reason, unless one was logged less than a
// minute before now.
func (l *journalLog) note(log *slog.Logger, now time.Time, reason string, attrs ...any) {
	l.mu.Lock()
	if l.seen == nil {
		l.seen = map[string]*journalLogEntry{}
	}
	e := l.seen[reason]
	skipped := 0
	switch {
	case e == nil:
		l.seen[reason] = &journalLogEntry{last: now}
	case now.Sub(e.last) >= journalLogEvery:
		skipped = e.skipped
		e.last, e.skipped = now, 0
	default:
		e.skipped++
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	attrs = append([]any{"code", 550}, attrs...)
	attrs = append(attrs, "reason", reason)
	if skipped > 0 {
		attrs = append(attrs, "not_logged", skipped)
	}
	log.Error("smtp journal address refused", attrs...)
}
