package archive_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/jreport/jreporttest"
	"github.com/keepia/archive/internal/quota"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// Exchange Online journal reports from the alternate journaling mailbox
// (keepia/archive#64). Every journal address is generated at run time: no
// address is written into the repository.

type exchangeEnv struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	db     *pgx.Conn
	blobs  *blobstore.Store
	data   string
	user   *store.User
	logBuf bytes.Buffer
}

func newExchangeEnv(t *testing.T) *exchangeEnv {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	e := &exchangeEnv{t: t, ctx: context.Background(), st: st, data: t.TempDir()}
	var err error
	if e.blobs, err = blobstore.New(e.data); err != nil {
		t.Fatal(err)
	}
	if e.user, err = st.CreateUser(e.ctx, "anna", "h", false); err != nil {
		t.Fatal(err)
	}
	if e.db, err = pgx.Connect(e.ctx, url); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.db.Close(context.Background()) })
	return e
}

func (e *exchangeEnv) smtpAccount(name string) *store.Account {
	e.t.Helper()
	acc := &store.Account{Name: name, Enabled: true, OwnerID: &e.user.ID}
	if err := e.st.CreateSMTPAccount(e.ctx, acc, []string{name + "@archive.test"}); err != nil {
		e.t.Fatal(err)
	}
	return acc
}

// journalAddress creates a journal address of acc at now, with grace for
// the one before it, and returns it and its hint.
func (e *exchangeEnv) journalAddress(acc *store.Account, grace time.Duration, now time.Time) (string, string) {
	e.t.Helper()
	cur, err := e.st.GetAccount(e.ctx, acc.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	local, hash, hint, err := auth.NewJournalAddressSecret()
	if err != nil {
		e.t.Fatal(err)
	}
	if _, _, err := e.st.CreateSMTPCredential(e.ctx, cur.Ref(), store.NewSMTPCredential{
		Kind: store.SMTPKindJournal, Hash: hash, Hint: hint, Grace: grace, Now: now,
	}); err != nil {
		e.t.Fatal(err)
	}
	return local + "@archive.test", hint
}

func (e *exchangeEnv) importer() *archive.Importer {
	return &archive.Importer{Store: e.st, Blobs: e.blobs, Now: func() time.Time { return importStart },
		Logger: slog.New(slog.NewTextHandler(&e.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
}

// run imports the source into acc.
func (e *exchangeEnv) run(acc *store.Account, format, path string) *archive.ExchangeImportResult {
	e.t.Helper()
	folders, _, err := archive.JournalImportFolders(format, path)
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := e.importer().ImportExchangeReports(e.ctx, acc, folders)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *exchangeEnv) int(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// blobFiles counts the message files in the blob store.
func (e *exchangeEnv) blobFiles() int {
	e.t.Helper()
	n := 0
	err := filepath.WalkDir(e.data, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

// envelope is a stored message's envelope in acc's JOURNAL.
type envelope struct {
	from  string
	rcpts []string
	at    time.Time
	locs  int
}

// envelopeOf returns the envelope of the message with the SHA-256 in acc;
// locs counts its locations there.
func (e *exchangeEnv) envelopeOf(acc *store.Account, sha string) envelope {
	e.t.Helper()
	var env envelope
	err := e.db.QueryRow(e.ctx, `SELECT v.mail_from, v.rcpt_to, v.received_at, count(*) OVER ()
		FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN envelopes v ON v.location_id = l.id
		WHERE f.account_id = $1 AND f.name = 'JOURNAL' AND l.message_sha256 = $2`, acc.ID, sha).Scan(&env.from, &env.rcpts, &env.at, &env.locs)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		e.t.Fatal(err)
	}
	return env
}

// exchangeOriginal is an original with the subject, as Exchange attaches
// it.
func exchangeOriginal(subject string) string {
	return "From: Alice <alice@example.com>\r\nTo: bob@example.com\r\nSubject: " + subject + "\r\n" +
		"Message-ID: <" + subject + "@example.com>\r\nDate: Tue, 1 Dec 2026 08:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\nGrüße aus Köln.\r\n"
}

// exchangeReport is a journal report of exchangeOriginal(subject) sent to
// the journal address to, with a Date, and with the extra field lines.
func exchangeReport(to, subject, fields, cte string) []byte {
	r := jreporttest.BuildTo(to, "Sender: alice@example.com\r\nSubject: "+subject+"\r\nTo: bob@example.com\r\n"+
		"Bcc: carol@example.com\r\n"+fields, exchangeOriginal(subject), cte, true)
	return bytes.Replace(r, []byte("X-MS-Journal-Report:\r\n"), []byte("X-MS-Journal-Report:\r\nDate: Wed, 2 Dec 2026 09:00:00 +0000\r\n"), 1)
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// lf turns CRLF into LF, as an mbox export holds messages.
func lf(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }

// mboxOf writes the messages into an mbox file, LF only.
func mboxOf(t *testing.T, msgs ...[]byte) string {
	t.Helper()
	var b bytes.Buffer
	for _, m := range msgs {
		b.WriteString("From MAILER-DAEMON Wed Dec  2 10:00:00 2026\n")
		b.Write(lf(m))
		b.WriteString("\n")
	}
	path := filepath.Join(t.TempDir(), "alternate.mbox")
	writeFile(t, path, b.Bytes())
	return path
}

// skipsBy returns the reason and the hints of each skipped position.
func skipsBy(res *archive.ExchangeImportResult) map[string]archive.ExchangeSkip {
	out := map[string]archive.ExchangeSkip{}
	for _, s := range res.Skips {
		out[s.Position] = s
	}
	return out
}

// The mixed export of an alternate journaling mailbox (plan Revision 2):
// the reports for the account's current, superseded and long-revoked
// journal addresses are stored with their envelopes, also one sent to an
// address with an extension and one in a bounce without a delivery-status
// part (the report's To: decides); the reports for another account's
// address, an unknown journal address, another vendor's address and one
// for both accounts, and a message without a report, are skipped and
// listed, with the hints only; nothing of them is written, the other
// account gains nothing, and the run is partial.
//
// Counter-proofs: without the recipient check every report is stored; with
// the check on usable addresses only (store.SMTPJournalAddress), the
// superseded and revoked reports are skipped; accepting a report when any
// recipient matches stores "both"; without the "+" cut the "plus" report
// is skipped; taking the bounce's To: instead of the report's skips
// "nostatus".
func TestImportExchangeReportsMixedExport(t *testing.T) {
	e := newExchangeEnv(t)
	alice, bob := e.smtpAccount("alice"), e.smtpAccount("bob")
	long := time.Now().Add(-90 * 24 * time.Hour)
	revoked, _ := e.journalAddress(alice, 0, long)
	superseded, _ := e.journalAddress(alice, 0, long) // revokes the first
	current, _ := e.journalAddress(alice, 30*24*time.Hour, time.Now())
	others, othersHint := e.journalAddress(bob, 0, time.Now())
	unknownLocal, _, unknownHint, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	unknown := unknownLocal + "@archive.test"
	vendor := "archive-journal@vendor.example"
	plus := strings.Replace(strings.ToUpper(current), "@", "+tenant@", 1)

	dir := t.TempDir()
	msgs := map[string][]byte{
		"01-current.eml":    jreporttest.Bounce([]string{current}, exchangeReport(current, "current", "", "")),
		"02-superseded.eml": exchangeReport(superseded, "superseded", "", "base64"),
		"03-revoked.eml":    jreporttest.Bounce([]string{revoked}, exchangeReport(revoked, "revoked", "", "")),
		"04-plus.eml":       jreporttest.Bounce([]string{plus}, exchangeReport(plus, "plus", "Cc: "+plus+"\r\n", "")),
		"05-nostatus.eml":   jreporttest.Bounce(nil, exchangeReport(current, "nostatus", "", "")),
		"06-other.eml":      jreporttest.Bounce([]string{others}, exchangeReport(others, "other", "", "")),
		"07-unknown.eml":    exchangeReport(unknown, "unknown", "", ""),
		"08-vendor.eml":     jreporttest.Bounce([]string{vendor}, exchangeReport(vendor, "vendor", "", "")),
		"09-both.eml":       jreporttest.Bounce([]string{current, others}, exchangeReport(current, "both", "", "")),
		"10-plain.eml":      []byte(exchangeOriginal("plain")),
		"11-neither.eml":    jreporttest.Bounce(nil, exchangeReport("", "neither", "", "")),
	}
	for name, m := range msgs {
		writeFile(t, filepath.Join(dir, name), m)
	}

	res := e.run(alice, "eml", dir)
	t0 := res.Total()
	if res.Status != "partial" || t0.Read != 11 || t0.Stored != 5 || t0.Merged != 0 || t0.Skipped != 6 {
		t.Fatalf("result %+v %+v", res.Status, t0)
	}
	skips := skipsBy(res)
	for pos, want := range map[string]struct {
		reason string
		hints  []string
	}{
		"06-other.eml":   {archive.ReasonOtherJournal, []string{"…" + othersHint}},
		"07-unknown.eml": {archive.ReasonOtherJournal, []string{"…" + unknownHint}},
		"08-vendor.eml":  {archive.ReasonOtherJournal, []string{"…rnal"}},
		"09-both.eml":    {archive.ReasonOtherJournal, []string{"…" + current[len(current)-len("@archive.test")-4:len(current)-len("@archive.test")], "…" + othersHint}},
		"10-plain.eml":   {archive.ReasonNoReport, nil},
		"11-neither.eml": {archive.ReasonNoJournal, nil},
	} {
		s, ok := skips[pos]
		if !ok || s.Reason != want.reason || !slices.Equal(s.Hints, want.hints) || s.Folder != "." {
			t.Errorf("%s: %+v, want %+v", pos, s, want)
		}
	}
	if len(skips) != 6 {
		t.Errorf("skips %+v", res.Skips)
	}

	for _, subject := range []string{"current", "superseded", "revoked", "plus", "nostatus"} {
		env := e.envelopeOf(alice, shaOf([]byte(exchangeOriginal(subject))))
		if env.locs != 1 || env.from != "alice@example.com" || !slices.Equal(env.rcpts, []string{"bob@example.com", "carol@example.com"}) ||
			!env.at.Equal(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("%s: envelope %+v", subject, env)
		}
	}
	// Nothing of the skipped messages is written: only the five
	// originals are in the blob store and the database.
	if n := e.blobFiles(); n != 5 {
		t.Errorf("%d files in the blob store", n)
	}
	if n := e.int("SELECT count(*) FROM messages"); n != 5 {
		t.Errorf("%d messages", n)
	}
	if n := e.int("SELECT count(*) FROM envelopes"); n != 5 {
		t.Errorf("%d envelopes", n)
	}
	if n := e.int("SELECT count(*) FROM message_locations l JOIN folders f ON f.id = l.folder_id WHERE f.account_id = $1", bob.ID); n != 0 {
		t.Errorf("the other account gained %d locations", n)
	}
}

// Part 4's leak test: no journal address of the export, the account's or
// another's, appears in the result, a log line, or a stored envelope or
// message row, in any case; the hints do appear in the skip list.
//
// Counter-proof: listing the recipient address instead of its hint in
// the skip makes it fail.
func TestImportExchangeReportsLeak(t *testing.T) {
	e := newExchangeEnv(t)
	alice, bob := e.smtpAccount("alice"), e.smtpAccount("bob")
	own, _ := e.journalAddress(alice, 0, time.Now())
	other, otherHint := e.journalAddress(bob, 0, time.Now())
	unknownLocal, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	ownPlus := strings.Replace(own, "@", "+x@", 1)
	path := mboxOf(t,
		jreporttest.Bounce([]string{own}, exchangeReport(own, "own", "Cc: "+ownPlus+", "+other+"\r\n", "")),
		jreporttest.Bounce([]string{ownPlus}, exchangeReport(own, "ownplus", "Recipient: "+own+"\r\n", "base64")),
		jreporttest.Bounce([]string{other}, exchangeReport(other, "other", "", "")),
		jreporttest.Bounce([]string{own, other}, exchangeReport(own, "both", "", "")),
		exchangeReport(unknownLocal+"@archive.test", "unknown", "", ""),
	)
	res := e.run(alice, "mbox", path)
	if t0 := res.Total(); t0.Stored != 2 || t0.Skipped != 3 {
		t.Fatalf("result %+v", t0)
	}
	locals := []string{strings.Split(own, "@")[0], strings.Split(other, "@")[0], unknownLocal}
	var dump bytes.Buffer
	dump.WriteString(e.logBuf.String())
	for _, s := range res.Skips {
		dump.WriteString(s.Position + s.Reason + s.Detail + strings.Join(s.Hints, ","))
	}
	rows, err := e.db.Query(e.ctx, "SELECT mail_from || ' ' || rcpt_text || ' ' || helo FROM envelopes UNION ALL "+
		"SELECT coalesce(from_addr, '') || ' ' || coalesce(subject, '') FROM messages")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		dump.WriteString(s + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.ToLower(dump.String())
	for _, l := range locals {
		if strings.Contains(all, l) || strings.Contains(all, l[len(l)-12:]) {
			t.Errorf("a journal address leaked:\n%s", dump.String())
		}
	}
	if !strings.Contains(e.logBuf.String(), "…"+otherHint) || !strings.Contains(e.logBuf.String(), "exchange report skipped") {
		t.Errorf("the log does not name the skipped report's hint:\n%s", e.logBuf.String())
	}
}

// A bounce and a bare report in an mbox export, LF only: both originals
// are stored as the SMTP server stores them (CRLF, byte for byte), with
// their envelopes; a second run adds nothing; a delivery of the same
// original that came over SMTP gets no second location, its envelope
// gains the report's recipients.
//
// Counter-proofs: looking only at the top-level message skips the bounce;
// without the merge in store.ReceiveMessage the second run and the
// delivered original get a second location.
func TestImportExchangeReportsDeduplicates(t *testing.T) {
	e := newExchangeEnv(t)
	alice := e.smtpAccount("alice")
	addr, _ := e.journalAddress(alice, 0, time.Now())

	// "live" arrived over SMTP before: same bytes, other recipients.
	meta, err := archive.PutMeta(e.ctx, e.st, e.blobs, strings.NewReader(exchangeOriginal("live")), alice.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ReceiveMessage(e.ctx, alice.ID, meta, store.Envelope{MailFrom: "alice@example.com", RcptTo: []string{"dave@example.com"},
		ReceivedAt: time.Now(), HELO: "mx"}, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	path := mboxOf(t,
		jreporttest.Bounce([]string{addr}, exchangeReport(addr, "bounced", "", "")),
		exchangeReport(addr, "bare", "", "base64"),
		jreporttest.Bounce([]string{addr}, exchangeReport(addr, "live", "", "")),
	)
	res := e.run(alice, "mbox", path)
	if t0 := res.Total(); res.Status != "ok" || t0.Read != 3 || t0.Stored != 2 || t0.Merged != 1 || t0.Skipped != 0 {
		t.Fatalf("first run: %s %+v %+v", res.Status, t0, res.Skips)
	}
	for _, subject := range []string{"bounced", "bare"} {
		if env := e.envelopeOf(alice, shaOf([]byte(exchangeOriginal(subject)))); env.locs != 1 {
			t.Errorf("%s: %+v", subject, env)
		}
	}
	if env := e.envelopeOf(alice, meta.SHA256); env.locs != 1 ||
		!slices.Equal(env.rcpts, []string{"dave@example.com", "bob@example.com", "carol@example.com"}) {
		t.Errorf("live: %+v", env)
	}
	files := e.blobFiles()

	res = e.run(alice, "mbox", path)
	if t0 := res.Total(); res.Status != "ok" || t0.Stored != 0 || t0.Merged != 3 {
		t.Fatalf("second run: %+v", t0)
	}
	if n := e.int("SELECT count(*) FROM message_locations"); n != 3 {
		t.Errorf("%d locations after the second run", n)
	}
	if n := e.blobFiles(); n != files {
		t.Errorf("%d files after the second run, %d before", n, files)
	}
}

// Messages over the size limit are skipped and listed, nothing written;
// only the account's smtp kind, enabled and not removed, takes the
// import.
//
// Counter-proofs: without the check of Enabled the disabled account takes
// the import; reading the original without the rest of the source stores
// the message over the limit.
func TestImportExchangeReportsRefusals(t *testing.T) {
	e := newExchangeEnv(t)
	alice := e.smtpAccount("alice")
	addr, _ := e.journalAddress(alice, 0, time.Now())
	big := append(jreporttest.Bounce([]string{addr}, exchangeReport(addr, "big", "", "")), []byte(strings.Repeat("x", 4096)+"\r\n")...)
	path := mboxOf(t, big)
	folders, _, err := archive.JournalImportFolders("mbox", path)
	if err != nil {
		t.Fatal(err)
	}
	im := e.importer()
	im.MaxMessageSize = int64(len(lf(big))) - 100 // the limit counts the source bytes; the report itself fits
	res, err := im.ImportExchangeReports(e.ctx, alice, folders)
	if err != nil || res.Status != "partial" || len(res.Skips) != 1 || res.Skips[0].Reason != archive.ReasonTooLarge ||
		res.Skips[0].Position != "message 1 at byte 0" {
		t.Fatalf("too large: %+v %v", res, err)
	}
	if n := e.blobFiles(); n != 0 {
		t.Errorf("%d files of a message over the limit", n)
	}

	if _, err := e.db.Exec(e.ctx, "UPDATE accounts SET enabled = FALSE WHERE id = $1", alice.ID); err != nil {
		t.Fatal(err)
	}
	if res, err := e.importer().ImportExchangeReports(e.ctx, alice, folders); !errors.Is(err, archive.ErrAccountDisabled) || res != nil {
		t.Errorf("disabled: %+v %v", res, err)
	}
	if _, err := e.db.Exec(e.ctx, "UPDATE accounts SET enabled = TRUE, removed_at = now() WHERE id = $1", alice.ID); err != nil {
		t.Fatal(err)
	}
	if res, err := e.importer().ImportExchangeReports(e.ctx, alice, folders); !errors.Is(err, archive.ErrAccountRemoved) || res != nil {
		t.Errorf("removed: %+v %v", res, err)
	}
	imp := &store.Account{Kind: store.KindImport, Name: "piler", OwnerID: &e.user.ID}
	if err := e.st.CreateAccount(e.ctx, imp); err != nil {
		t.Fatal(err)
	}
	if _, err := e.importer().ImportExchangeReports(e.ctx, imp, folders); err == nil {
		t.Error("an import account took the import")
	}
	if n := e.blobFiles(); n != 0 {
		t.Errorf("%d files", n)
	}
}

// An import of reports pauses once the account's group is full: the
// report before is stored; a run of a full group does not start; once
// space is freed the rerun stores the rest.
//
// Counter-proof: without the storage gate before each message, the first
// run stores all of them.
func TestExchangeImportPauses(t *testing.T) {
	p := newPauseFixture(t)
	acc := &store.Account{Name: "journal", Enabled: true, OwnerID: &p.ann.ID}
	if err := p.store.CreateSMTPAccount(p.ctx, acc, []string{"archive@archive.local"}); err != nil {
		t.Fatal(err)
	}
	cur, err := p.store.GetAccount(p.ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	local, hash, hint, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.store.CreateSMTPCredential(p.ctx, cur.Ref(), store.NewSMTPCredential{Kind: store.SMTPKindJournal, Hash: hash, Hint: hint, Now: p.clock()}); err != nil {
		t.Fatal(err)
	}
	addr := local + "@archive.local"
	var msgs [][]byte
	for _, s := range []string{"p1", "p2", "p3"} {
		msgs = append(msgs, jreporttest.Bounce([]string{addr}, exchangeReport(addr, s, "", "")))
	}
	folders, _, err := archive.JournalImportFolders("mbox", mboxOf(t, msgs...))
	if err != nil {
		t.Fatal(err)
	}
	p.setQuota(p.groupA, one(1))
	im := &archive.Importer{Store: p.store, Blobs: p.blobs, Storage: p.gate(0), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	res, err := im.ImportExchangeReports(p.ctx, acc, folders)
	if !errors.Is(err, quota.ErrStorageFull) || res.Status != "partial" || res.Total().Stored != 1 {
		t.Fatalf("import: %+v, %v", res, err)
	}
	if res, err := im.ImportExchangeReports(p.ctx, acc, folders); !errors.Is(err, quota.ErrStorageFull) || res != nil {
		t.Fatalf("while full: %+v, %v", res, err)
	}
	p.setQuota(p.groupA, nil)
	p.later()
	res, err = im.ImportExchangeReports(p.ctx, acc, folders)
	if err != nil || res.Total().Stored != 2 || res.Total().Merged != 1 {
		t.Fatalf("rerun: %+v, %v", res, err)
	}
	if n := p.locations(acc.ID); n != 3 {
		t.Fatalf("%d locations", n)
	}
}

// The delivery-status parts of a message are read up to 1 MiB together; a
// bounce with more is not taken for one, and nothing of it is stored.
//
// Counter-proof: without the bound its recipients are checked, and it is
// skipped as another journal address.
func TestImportExchangeReportsLongDeliveryStatus(t *testing.T) {
	e := newExchangeEnv(t)
	alice := e.smtpAccount("alice")
	addr, _ := e.journalAddress(alice, 0, time.Now())
	var rcpts []string
	for range 12000 {
		rcpts = append(rcpts, "someone-in-the-tenant@example.com")
	}
	path := mboxOf(t, jreporttest.Bounce(append(rcpts, addr), exchangeReport(addr, "long", "", "")))
	res := e.run(alice, "mbox", path)
	if res.Status != "partial" || len(res.Skips) != 1 || res.Skips[0].Reason != archive.ReasonNoReport {
		t.Fatalf("%+v", res)
	}
	if n := e.blobFiles(); n != 0 {
		t.Errorf("%d files", n)
	}
}

// A delivery-status part over the bound inside a nested multipart ends
// the search too: the bounce is not taken for one, whatever its other
// delivery-status parts and the report's To: say. Here the first part
// names the account's journal address, the long one ends with another
// account's, and the report is addressed to the other account's.
//
// Counter-proof: without the failed flag the nested walk's end is not
// seen, and the other account's report is stored into alice's JOURNAL.
func TestImportExchangeReportsNestedLongDeliveryStatus(t *testing.T) {
	e := newExchangeEnv(t)
	alice, bob := e.smtpAccount("alice"), e.smtpAccount("bob")
	own, _ := e.journalAddress(alice, 0, time.Now())
	other, _ := e.journalAddress(bob, 0, time.Now())
	var b bytes.Buffer
	b.WriteString("From: x@tenant.example\r\nTo: y@tenant.example\r\nSubject: Undeliverable\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/report; report-type=delivery-status; boundary=\"o\"\r\n\r\n" +
		"--o\r\nContent-Type: multipart/mixed; boundary=\"i\"\r\n\r\n" +
		"--i\r\nContent-Type: message/delivery-status\r\n\r\nReporting-MTA: dns;t\r\n\r\nFinal-Recipient: rfc822;" + own + "\r\nAction: failed\r\n\r\n" +
		"--i\r\nContent-Type: message/delivery-status\r\n\r\nReporting-MTA: dns;t\r\n")
	for range 30000 {
		b.WriteString("\r\nFinal-Recipient: rfc822;someone-in-the-tenant@example.com\r\nAction: failed\r\n")
	}
	b.WriteString("\r\nFinal-Recipient: rfc822;" + other + "\r\nAction: failed\r\n\r\n--i--\r\n\r\n")
	b.WriteString("--o\r\nContent-Type: message/rfc822\r\n\r\n")
	b.Write(exchangeReport(other, "nested", "", ""))
	b.WriteString("\r\n--o--\r\n")
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "nested.eml"), b.Bytes())
	res := e.run(alice, "eml", dir)
	if t0 := res.Total(); res.Status != "partial" || t0.Stored != 0 || len(res.Skips) != 1 || res.Skips[0].Reason != archive.ReasonNoReport {
		t.Fatalf("%+v", res)
	}
	if n := e.blobFiles(); n != 0 {
		t.Errorf("%d files", n)
	}
}

// base64Bounce is jreporttest.Bounce with the report attached in base64;
// damage, unless negative, replaces the 4 characters of the encoding that
// hold the report's byte at that offset with "!!!!".
func base64Bounce(recipients []string, report []byte, damage int) []byte {
	enc := base64.StdEncoding.EncodeToString(report)
	if damage >= 0 {
		i := damage / 3 * 4
		enc = enc[:i] + "!!!!" + enc[i+4:]
	}
	var w strings.Builder
	for len(enc) > 76 {
		w.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	w.WriteString(enc)
	return bytes.Replace(jreporttest.Bounce(recipients, []byte("@REPORT@")), []byte("Content-Type: message/rfc822\r\n\r\n@REPORT@"),
		[]byte("Content-Type: message/rfc822\r\nContent-Transfer-Encoding: base64\r\n\r\n"+w.String()), 1)
}

// A report whose content cannot be decoded, while the source reads
// cleanly, is skipped and listed as "cannot read it" with a fixed detail,
// and the run goes on: the good reports before and after it are stored,
// nothing of the damaged one stays in the blob store, and the run is
// partial (exit code 1). A rerun merges the good ones and lists the
// damaged one again. The damage: a corrupt or truncated base64 original,
// a base64 bounce part corrupt in the original or in the report's field
// part (where jreport.Unwrap meets it), and a byte quoted-printable
// forbids in a bounce part; in an mbox the skip names the message and its
// byte.
//
// Counter-proofs: with contentFailed returning false, each run ends
// failed with the decoder's error; without the check after Unwrap, the
// field-part case does.
func TestImportExchangeReportsDamaged(t *testing.T) {
	const closing = "\r\n--jr-boundary--\r\n"
	for _, c := range []struct {
		name, format string
		bad          func(own string) []byte
	}{
		{"base64 original", "eml", func(own string) []byte {
			r := exchangeReport(own, "bad", "", "base64")
			i := bytes.LastIndex(r, []byte(closing))
			return append(append(append([]byte{}, r[:i-4]...), "!!!!"...), r[i:]...)
		}},
		{"truncated base64 original", "eml", func(own string) []byte {
			r := exchangeReport(own, "bad", "", "base64")
			return r[:bytes.LastIndex(r, []byte(closing))-6]
		}},
		{"base64 bounce part", "eml", func(own string) []byte {
			r := exchangeReport(own, "bad", "", "")
			return base64Bounce([]string{own}, r, len(r)-3)
		}},
		{"base64 bounce part, in the field part", "eml", func(own string) []byte {
			r := exchangeReport(own, "bad", "", "")
			return base64Bounce([]string{own}, r, bytes.Index(r, []byte("Bcc: carol")))
		}},
		{"quoted-printable bounce part", "eml", func(own string) []byte {
			r := bytes.Replace(exchangeReport(own, "bad", "", ""), []byte("Grüße"), []byte("Gr\x01üße"), 1)
			b := jreporttest.Bounce([]string{own}, r)
			return bytes.Replace(b, []byte("Content-Type: message/rfc822\r\n\r\nFrom: Microsoft"),
				[]byte("Content-Type: message/rfc822\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nFrom: Microsoft"), 1)
		}},
		{"base64 original in an mbox", "mbox", func(own string) []byte {
			r := exchangeReport(own, "bad", "", "base64")
			i := bytes.LastIndex(r, []byte(closing))
			return append(append(append([]byte{}, r[:i-4]...), "!!!!"...), r[i:]...)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newExchangeEnv(t)
			alice := e.smtpAccount("alice")
			own, _ := e.journalAddress(alice, 0, time.Now())
			msgs := [][]byte{
				base64Bounce([]string{own}, exchangeReport(own, "good1", "", ""), -1),
				c.bad(own),
				exchangeReport(own, "good2", "", "base64"),
			}
			path, want := t.TempDir(), "02-bad.eml"
			if c.format == "mbox" {
				path, want = mboxOf(t, msgs...), "message 2 at byte "
			} else {
				for i, name := range []string{"01-good.eml", "02-bad.eml", "03-good.eml"} {
					writeFile(t, filepath.Join(path, name), msgs[i])
				}
			}
			for run, stored := range []int{2, 0} {
				res := e.run(alice, c.format, path)
				t0 := res.Total()
				if res.Status != "partial" || t0.Read != 3 || t0.Stored != stored || t0.Merged != 2-stored || t0.Skipped != 1 || len(res.Skips) != 1 {
					t.Fatalf("run %d: %+v", run+1, res)
				}
				if s := res.Skips[0]; !strings.HasPrefix(s.Position, want) || s.Reason != archive.ReasonUnreadable ||
					s.Detail != archive.DetailDamaged || len(s.Hints) != 0 {
					t.Errorf("run %d: skip %+v", run+1, s)
				}
			}
			for _, s := range []string{"good1", "good2"} {
				if env := e.envelopeOf(alice, shaOf([]byte(exchangeOriginal(s)))); env.locs != 1 {
					t.Errorf("%s: %+v", s, env)
				}
			}
			if n := e.int("SELECT count(*) FROM message_locations"); n != 2 {
				t.Errorf("%d locations", n)
			}
			if n := e.blobFiles(); n != 2 {
				t.Errorf("%d files in the blob store", n)
			}
			if strings.Contains(strings.ToLower(e.logBuf.String()), strings.ToLower(own)) {
				t.Error("a journal address leaked into the log")
			}
		})
	}
}

// A report field with an address that is not valid UTF-8 no longer stops
// the run at the envelope insert: the address is left out of the
// envelope, the original is stored with the other recipients.
//
// Counter-proof: with Address instead of envelopeAddress in jreport the
// run ends failed at the insert ("invalid byte sequence").
func TestImportExchangeReportsNotUTF8Address(t *testing.T) {
	e := newExchangeEnv(t)
	alice := e.smtpAccount("alice")
	own, _ := e.journalAddress(alice, 0, time.Now())
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "01-good.eml"), exchangeReport(own, "good1", "", ""))
	writeFile(t, filepath.Join(dir, "02-latin1.eml"), jreporttest.Bounce([]string{own}, exchangeReport(own, "latin1", "Cc: jos\xe9@example.com\r\n", "")))
	writeFile(t, filepath.Join(dir, "03-good.eml"), exchangeReport(own, "good2", "", ""))
	res := e.run(alice, "eml", dir)
	if t0 := res.Total(); res.Status != "ok" || t0.Stored != 3 || t0.Skipped != 0 {
		t.Fatalf("%+v", res)
	}
	env := e.envelopeOf(alice, shaOf([]byte(exchangeOriginal("latin1"))))
	if want := []string{"bob@example.com", "carol@example.com"}; env.locs != 1 || !slices.Equal(env.rcpts, want) {
		t.Errorf("envelope %+v, want recipients %q", env, want)
	}
	if n := e.blobFiles(); n != 3 {
		t.Errorf("%d files in the blob store", n)
	}
}

// An error of the blob store still ends the run, as failed, and names the
// message at which it arose; nothing is listed as skipped.
//
// Counter-proofs: taking every error of PutFor for the content's skips the
// message and ends the run partial; without the position the error does
// not name the file.
func TestImportExchangeReportsBlobStoreError(t *testing.T) {
	e := newExchangeEnv(t)
	alice := e.smtpAccount("alice")
	own, _ := e.journalAddress(alice, 0, time.Now())
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "01-report.eml"), exchangeReport(own, "report", "", "base64"))
	// The blob store's temporary directory is a file: every Put fails.
	tmp := filepath.Join(e.data, "tmp")
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	writeFile(t, tmp, []byte("not a directory"))
	folders, _, err := archive.JournalImportFolders("eml", dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.importer().ImportExchangeReports(e.ctx, alice, folders)
	if err == nil || !strings.HasPrefix(err.Error(), ".: 01-report.eml: ") || res.Status != "failed" || res.Total().Skipped != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
}
