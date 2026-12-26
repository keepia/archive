package archive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/jreport"
	"github.com/pklnx/archivum/internal/mailbox"
	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/quota"
	"github.com/pklnx/archivum/internal/store"
)

// Exchange Online journal reports from the alternate journaling mailbox
// (pklnx/archivum#64). Exchange Online sends a journal report it could not
// deliver (after 24 hours of 4xx, or at once after a 5xx) to the tenant's
// alternate journaling mailbox, as the attachment of a bounce. An export
// of that mailbox comes back through ImportExchangeReports, which stores
// each report's original exactly as the SMTP server would have: unwrapped
// by jreport, with the report's envelope, through store.ReceiveMessage, so
// that it merges with a delivery of the same original and with a second
// run.
//
// The alternate journaling mailbox collects the failed reports of the
// whole tenant, for every journal address, and may hold other vendors'
// reports. So a report is stored only if every journal recipient found
// belongs to the account: the SHA-256 of its lower-cased local part, cut
// at the first "+" (jreport.LocalPart), is a journal address of the
// account in any state (store.SMTPJournalAddressAccount). Nothing of any
// other message is written, and a journal address is never logged or
// returned: skipped reports name their recipients by hint, the last 4
// characters of the local part.

// Reasons an Exchange report import skips a message.
const (
	ReasonNoReport     = "not an Exchange Online journal report"
	ReasonOtherJournal = "another journal address"
	ReasonNoJournal    = "no journal recipient"
	ReasonTooLarge     = "larger than the limit"
	ReasonUnreadable   = "cannot read it"
	// DetailDamaged is the detail of a message skipped as ReasonUnreadable
	// whose source read cleanly but whose content cannot be decoded.
	DetailDamaged          = "its content cannot be decoded"
	maxExchangeHeaderBytes = jreport.MaxHeaderBytes
	// maxDeliveryStatusBytes bounds the message/delivery-status parts of
	// one message together; a bounce with more is not taken for one.
	maxDeliveryStatusBytes = 1 << 20
	// maxExchangeDepth bounds the nesting of multiparts searched for the
	// report.
	maxExchangeDepth = 4
	// maxSkipHints bounds the hints listed for one skipped message.
	maxSkipHints = 20
)

// ExchangeFolderResult counts what an Exchange report import did with one
// source folder.
type ExchangeFolderResult struct {
	Folder string
	Read   int // messages read from the source
	Stored int // originals stored in a new location of JOURNAL
	// Merged counts originals JOURNAL held already with an envelope (a
	// delivery or an earlier run): their envelope gained the new
	// recipients, if any.
	Merged  int
	Skipped int
	// Deleted counts originals deleted by retention that were not
	// archived again.
	Deleted int
}

// ExchangeSkip is a message an Exchange report import skipped.
type ExchangeSkip struct {
	Folder string
	// Position names the message in its source folder: "message N at
	// byte B" in an mbox, "message N" in a Maildir, the file name of an
	// .eml file.
	Position string
	Reason   string
	// Detail says more for some reasons, never an address.
	Detail string
	// Hints name the journal recipients of a report skipped as
	// ReasonOtherJournal, each by the last 4 characters of its local part
	// ("…abcd"); never an address.
	Hints []string
	// MoreHints counts the hints left out above 20.
	MoreHints int
}

// ExchangeImportResult is the outcome of an Exchange report import.
type ExchangeImportResult struct {
	Status  string // ok, partial or failed
	Folders []ExchangeFolderResult
	Skips   []ExchangeSkip
}

// Total sums the folder results.
func (r *ExchangeImportResult) Total() ExchangeFolderResult {
	var t ExchangeFolderResult
	for _, f := range r.Folders {
		t.Read += f.Read
		t.Stored += f.Stored
		t.Merged += f.Merged
		t.Skipped += f.Skipped
		t.Deleted += f.Deleted
	}
	return t
}

// journalOwners is what the recipient check asks the store.
type journalOwners interface {
	SMTPJournalAddressAccount(ctx context.Context, hash []byte) (*store.SMTPJournal, error)
}

// ImportExchangeReports stores the originals of the Exchange Online
// journal reports in the folders into the journal folder of the smtp
// account acc, each with the envelope from its report, as a delivery over
// SMTP would have. A message is the report if it has X-MS-Journal-Report;
// otherwise the report is the first message/rfc822 part with
// X-MS-Journal-Report of a multipart message (a bounce). Before anything
// of a message is written, the report's journal recipients are checked:
// those of the bounce's message/delivery-status parts before the report
// (Original-Recipient, Final-Recipient), else the report's own To:. Every
// one of them must be a journal address of acc, in any state. Any other
// message is skipped and listed: without a report, with a report for
// another journal address or without a journal recipient, too large or
// unreadable, also when its content cannot be decoded (a damaged transfer
// encoding or MIME structure of the bounce, the report or the original).
// A skipped message ends the run partial. Errors of the store, the blob
// store or the source end the run; one that arises at a message names the
// message's position.
//
// The account must be enabled and not removed. The import holds the
// account's sync lock for writing, like ImportJournal; deliveries go on.
// The storage gate is asked before every message. Each original is
// committed on its own, so a re-run adds only what is missing.
func (im *Importer) ImportExchangeReports(ctx context.Context, acc *store.Account, folders []mailbox.SourceFolder) (*ExchangeImportResult, error) {
	if acc.Kind != store.KindSMTP {
		return nil, errors.New("not an smtp account")
	}
	unlock, ok, err := im.Store.TryLockSyncForWrite(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrSyncRunning
	}
	defer unlock()
	fresh, err := im.Store.GetAccount(ctx, acc.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && fresh.RemovedAt != nil {
		return nil, ErrAccountRemoved
	}
	if err != nil {
		return nil, err
	}
	if fresh.Kind != store.KindSMTP {
		return nil, errors.New("not an smtp account")
	}
	if !fresh.Enabled {
		return nil, ErrAccountDisabled
	}
	if err := im.Storage.Admit(fresh.GroupID); err != nil {
		return nil, err
	}

	res := &ExchangeImportResult{}
	started := im.now()
	log := im.logger().With("account", fresh.Name)
	check := &recipientCheck{owners: im.Store, account: fresh.ID, known: map[string]int64{}}
	var runErr error
	for _, sf := range folders {
		res.Folders = append(res.Folders, ExchangeFolderResult{Folder: sf.Name})
		x := &exchangeImport{im: im, account: fresh, check: check, res: res, fr: &res.Folders[len(res.Folders)-1],
			folder: sf.Name, log: log.With("folder", sf.Name), lookup: im.Store.NewLookup(fresh.ID)}
		if err := x.run(ctx, sf); err != nil {
			runErr = fmt.Errorf("%s: %w", sf.Name, err)
			break
		}
	}
	t := res.Total()
	switch {
	case errors.Is(runErr, quota.ErrStorageFull):
		res.Status = "partial" // paused; what was stored stays
	case runErr != nil:
		res.Status = "failed"
	case t.Skipped > 0:
		res.Status = "partial"
	default:
		res.Status = "ok"
	}
	log.Info("import finished", "exchange_reports", true, "status", res.Status, "read", t.Read, "stored", t.Stored,
		"merged", t.Merged, "skipped", t.Skipped, "deleted", t.Deleted, "duration", im.now().Sub(started).Round(time.Millisecond))
	return res, runErr
}

// ErrAccountDisabled is returned for an import of Exchange reports into a
// disabled smtp account: it would not receive them either.
var ErrAccountDisabled = errors.New("the account is disabled")

// exchangeImport is ImportExchangeReports in one source folder.
type exchangeImport struct {
	im      *Importer
	account *store.Account
	check   *recipientCheck
	res     *ExchangeImportResult
	fr      *ExchangeFolderResult
	folder  string
	log     *slog.Logger
	lookup  *store.Lookup
}

func (x *exchangeImport) run(ctx context.Context, sf mailbox.SourceFolder) error {
	err := x.im.readSourceSkipping(sf, x.log, func(body io.Reader, m sourceMessage) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := x.im.Storage.Admit(x.account.GroupID); err != nil {
			return err
		}
		x.fr.Read++
		if err := x.message(ctx, body, m); err != nil {
			return fmt.Errorf("%s: %w", m.position(), err)
		}
		return nil
	}, func(m sourceMessage, reason string) {
		x.fr.Read++
		x.skip(m, reason, "", nil)
	})
	x.log.Info("import progress", "exchange_reports", true, "read", x.fr.Read, "stored", x.fr.Stored,
		"merged", x.fr.Merged, "skipped", x.fr.Skipped)
	return err
}

// message imports one source message.
func (x *exchangeImport) message(ctx context.Context, body io.Reader, m sourceMessage) error {
	src := &recordingReader{r: &sourceReader{r: body, left: x.im.maxSize()}}
	in := mailbox.NewCRLFReader(src)
	found := findReport(in)
	if x.sourceFailed(src, m) {
		return nil
	}
	if found == nil {
		x.skip(m, ReasonNoReport, "", nil)
		return nil
	}
	reason, hints, err := x.check.check(ctx, found.recipients)
	if err != nil {
		return err
	}
	if reason != "" {
		x.skip(m, reason, "", hints)
		return nil
	}
	// The reader of the report and the one handed to PutFor record the
	// first error they return: one that is not the source's (sourceFailed
	// first) is the content's, such as a damaged base64 body of the bounce
	// part or of the original, and skips the message instead of ending the
	// run.
	report := &recordingReader{r: found.report}
	rep, orig, err := jreport.Unwrap(report)
	if x.sourceFailed(src, m) || x.contentFailed(report, m) {
		return nil
	}
	switch {
	case errors.Is(err, jreport.ErrNotRecoverable):
		x.skip(m, ReasonNoReport, "its field part is too long", nil)
		return nil
	case err != nil:
		return err
	case !rep.Recognized:
		x.skip(m, ReasonNoReport, rep.Reason, nil)
		return nil
	}
	// The original ends only after the rest of the source message is
	// read, so that a message over the limit or a read error fails the
	// write: nothing of it stays in the blob store.
	content := &recordingReader{r: &thenDrain{r: orig, rest: in}}
	stored, err := PutFor(ctx, x.im.Blobs, content, x.lookup)
	if x.sourceFailed(src, m) || x.contentFailed(content, m) {
		return nil
	}
	if err != nil {
		return err
	}
	x.logReport(m, rep)
	meta, err := BuildMeta(x.im.Blobs, stored, true) // as Import: always the full work
	if err != nil {
		return err
	}
	env := store.Envelope{MailFrom: rep.Sender, RcptTo: rep.Recipients, ReceivedAt: found.date}
	if env.ReceivedAt.IsZero() {
		env.ReceivedAt = x.im.now()
	}
	metas := []store.MessageMeta{meta}
	var got store.ReceiveResult
	// A row the lookup found may be gone by the transaction, or the
	// account may have moved to another store (#35): the save is redone
	// for the current store, as for a batch.
	err = saveRedoing(ctx, x.im.Blobs, x.lookup, metas, func() error {
		k := metaKey(metas[0])
		var err error
		got, err = x.im.Store.ReceiveMessage(ctx, x.account.ID, metas[0], env, func() bool { return x.im.Blobs.ExistsIn(k.Store, k.SHA256) })
		return err
	})
	if err != nil {
		return err
	}
	switch {
	case got.Skipped:
		x.fr.Deleted++
		x.log.Info("exchange report deleted by retention, not archived again", append(m.logAttrs(), "sha256", meta.SHA256)...)
	case got.New:
		x.fr.Stored++
	default:
		x.fr.Merged++
	}
	return nil
}

// sourceFailed skips the message if reading the source failed: over the
// size limit or unreadable.
func (x *exchangeImport) sourceFailed(src *recordingReader, m sourceMessage) bool {
	var se *sourceError
	switch {
	case errors.Is(src.err, errTooLarge):
		x.skip(m, ReasonTooLarge, fmt.Sprintf("limit %d bytes", x.im.maxSize()), nil)
	case errors.As(src.err, &se):
		x.skip(m, ReasonUnreadable, "", nil)
		x.log.Warn("exchange report unreadable", append(m.logAttrs(), "err", se.err)...)
	default:
		return false
	}
	return true
}

// contentFailed skips the message if r returned an error, which is then
// the content's (after sourceFailed): it cannot be decoded. The error is
// not logged: its text may quote the content.
func (x *exchangeImport) contentFailed(r *recordingReader, m sourceMessage) bool {
	if r.err == nil {
		return false
	}
	x.skip(m, ReasonUnreadable, DetailDamaged, nil)
	return true
}

// skip counts and lists a skipped message.
func (x *exchangeImport) skip(m sourceMessage, reason, detail string, hints []string) {
	x.fr.Skipped++
	s := ExchangeSkip{Folder: x.folder, Position: m.position(), Reason: reason, Detail: detail}
	if len(hints) > maxSkipHints {
		s.Hints, s.MoreHints = hints[:maxSkipHints], len(hints)-maxSkipHints
	} else {
		s.Hints = hints
	}
	x.res.Skips = append(x.res.Skips, s)
	attrs := append(m.logAttrs(), "reason", reason)
	if detail != "" {
		attrs = append(attrs, "detail", detail)
	}
	if len(s.Hints) > 0 {
		attrs = append(attrs, "hints", strings.Join(s.Hints, " "))
	}
	if s.MoreHints > 0 {
		attrs = append(attrs, "more_hints", s.MoreHints)
	}
	x.log.Warn("exchange report skipped", attrs...)
}

// logReport logs what the unwrap of a report left out.
func (x *exchangeImport) logReport(m sourceMessage, rep *jreport.Report) {
	if rep.Dropped > 0 {
		x.log.Warn("exchange report recipients left out", append(m.logAttrs(), "count", rep.Dropped,
			"kept", len(rep.Recipients), "reason", fmt.Sprintf("more than %d recipients", jreport.MaxRecipients))...)
	}
	if rep.FieldsCut {
		x.log.Warn("exchange report recipients left out", append(m.logAttrs(),
			"reason", fmt.Sprintf("the field part is longer than %d bytes", jreport.MaxFieldBytes), "kept", len(rep.Recipients))...)
	}
}

// position names a message in its source folder for the skip list.
func (m sourceMessage) position() string {
	switch m.kind {
	case mailbox.KindMbox:
		return fmt.Sprintf("message %d at byte %d", m.index+1, m.offset)
	case mailbox.KindEML:
		return m.file
	}
	return fmt.Sprintf("message %d", m.index+1)
}

// recordingReader keeps the first error of r other than io.EOF, so that a
// failure of the source is told apart from a message that is not a
// report, however deep in the parsing it surfaced.
type recordingReader struct {
	r   io.Reader
	err error
}

func (s *recordingReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && s.err == nil {
		s.err = err
	}
	return n, err
}

// thenDrain reads r, then at its end reads rest to its end; an error of
// rest is r's last error.
type thenDrain struct {
	r, rest io.Reader
	done    bool
}

func (d *thenDrain) Read(p []byte) (int, error) {
	if d.done {
		return 0, io.EOF
	}
	n, err := d.r.Read(p)
	if errors.Is(err, io.EOF) {
		if _, derr := io.Copy(io.Discard, d.rest); derr != nil {
			return n, derr
		}
		d.done = true
	}
	return n, err
}

// recipientCheck decides whether a report's journal recipients are all
// the account's.
type recipientCheck struct {
	owners  journalOwners
	account int64
	// known maps the lower-cased local parts looked up in this run to
	// their account, 0 for none.
	known map[string]int64
}

// check returns "" if every recipient is a journal address of the
// account; otherwise the reason, with the hints of all recipients for
// ReasonOtherJournal.
func (c *recipientCheck) check(ctx context.Context, recipients []string) (string, []string, error) {
	var (
		hints []string
		ok    = true
		seen  = map[string]bool{}
	)
	for _, a := range recipients {
		local := asciiLower(jreport.LocalPart(a))
		if local == "" || seen[local] {
			continue
		}
		seen[local] = true
		hints = append(hints, hintOf(local))
		if !ok {
			continue
		}
		owner, err := c.owner(ctx, local)
		if err != nil {
			return "", nil, err
		}
		ok = owner == c.account
	}
	switch {
	case len(seen) == 0:
		return ReasonNoJournal, nil, nil
	case !ok:
		return ReasonOtherJournal, hints, nil
	}
	return "", nil, nil
}

// owner returns the account of the journal address with the local part,
// 0 for none. Only a well-formed local part can be one: others are not
// looked up.
func (c *recipientCheck) owner(ctx context.Context, local string) (int64, error) {
	if !auth.ValidJournalLocalPart(local) {
		return 0, nil
	}
	if id, ok := c.known[local]; ok {
		return id, nil
	}
	j, err := c.owners.SMTPJournalAddressAccount(ctx, auth.HashJournalLocalPart(local))
	var id int64
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return 0, err
	default:
		id = j.AccountID
	}
	c.known[local] = id
	return id, nil
}

// hintOf names a lower-cased local part by its last 4 characters, as a
// journal address's hint is stored; a local part of fewer than 8
// characters, or one with characters that are not printable, is shown as
// "…" alone.
func hintOf(local string) string {
	if utf8.RuneCountInString(local) < 8 || strings.IndexFunc(local, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 ||
		!utf8.ValidString(local) {
		return "…"
	}
	r := []rune(local)
	return "…" + string(r[len(r)-4:])
}

// asciiLower lower-cases only A to Z, as journal addresses are compared
// (auth.HashJournalLocalPart).
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// foundReport is a journal report found in a source message.
type foundReport struct {
	// report reads the report from its first header line on.
	report io.Reader
	// recipients are the journal recipients: of the bounce's
	// delivery-status parts, else of the report's To:.
	recipients []string
	// date is the report's Date, zero without one.
	date time.Time
}

// findReport finds the journal report in a message, reading it only up to
// the report's header; nil when there is none. Errors of r end the search
// with nil; the caller tells them apart (recordingReader).
func findReport(r io.Reader) *foundReport {
	br := bufio.NewReaderSize(r, 64<<10)
	hdr, h, ok := readMessageHeader(br)
	if !ok {
		return nil
	}
	if isJournalReport(h) {
		return newFoundReport(hdr, h, br, nil)
	}
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mt, "multipart/") || params["boundary"] == "" {
		return nil
	}
	return (&bounceWalk{}).walk(br, params["boundary"], 1)
}

// bounceWalk searches the parts of a bounce in order.
type bounceWalk struct {
	// status holds the recipients of the delivery-status parts seen.
	status []string
	// statusBytes counts the bytes of those parts.
	statusBytes int
	// failed tells that a delivery-status part could not be read or went
	// over maxDeliveryStatusBytes: the message is not taken for a bounce,
	// at any depth.
	failed bool
}

func (w *bounceWalk) walk(r io.Reader, boundary string, depth int) *foundReport {
	mr := multipart.NewReader(r, boundary)
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			return nil // the end, or a broken multipart: no report
		}
		mt, params, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		body := decodedPart(p)
		if body == nil {
			continue
		}
		switch {
		case mt == "message/delivery-status" || mt == "message/global-delivery-status":
			data, err := io.ReadAll(io.LimitReader(body, int64(maxDeliveryStatusBytes-w.statusBytes)+1))
			w.statusBytes += len(data)
			if err != nil || w.statusBytes > maxDeliveryStatusBytes {
				w.failed = true
				return nil
			}
			w.status = append(w.status, deliveryStatusRecipients(data)...)
		case strings.HasPrefix(mt, "multipart/") && params["boundary"] != "" && depth < maxExchangeDepth:
			if f := w.walk(body, params["boundary"], depth+1); f != nil || w.failed {
				return f
			}
		case mt == "message/rfc822" || mt == "message/global":
			br := bufio.NewReaderSize(body, 64<<10)
			hdr, h, ok := readMessageHeader(br)
			if ok && isJournalReport(h) {
				return newFoundReport(hdr, h, br, w.status)
			}
		}
	}
}

// newFoundReport is the report whose header was read from br; its journal
// recipients are status, else the addresses of its To:.
func newFoundReport(hdr []byte, h mail.Header, br *bufio.Reader, status []string) *foundReport {
	f := &foundReport{report: io.MultiReader(bytes.NewReader(hdr), br), recipients: status}
	if len(f.recipients) == 0 {
		f.recipients = headerAddresses(h["To"])
	}
	if d, err := h.Date(); err == nil {
		f.date = d
	}
	return f
}

// decodedPart reads a raw part decoded from its transfer encoding, nil for
// an encoding it does not know.
func decodedPart(p *multipart.Part) io.Reader {
	switch strings.ToLower(strings.TrimSpace(p.Header.Get("Content-Transfer-Encoding"))) {
	case "", "7bit", "8bit", "binary":
		return p
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, p)
	case "quoted-printable":
		return quotedprintable.NewReader(p)
	}
	return nil
}

// isJournalReport tells whether a header is a journal report's.
func isJournalReport(h mail.Header) bool {
	_, ok := h[textproto.CanonicalMIMEHeaderKey(jreport.JournalReportHeader)]
	return ok
}

// readMessageHeader reads a message's header, up to and with the blank
// line, at most maxExchangeHeaderBytes.
func readMessageHeader(br *bufio.Reader) ([]byte, mail.Header, bool) {
	var hdr []byte
	lineStart, fields := true, 0
	for {
		chunk, err := br.ReadSlice('\n')
		hdr = append(hdr, chunk...)
		if len(hdr) > maxExchangeHeaderBytes {
			return nil, nil, false
		}
		if errors.Is(err, bufio.ErrBufferFull) && len(chunk) > 0 {
			lineStart = false
			continue
		}
		if err != nil {
			return nil, nil, false
		}
		if lineStart && (string(chunk) == "\r\n" || string(chunk) == "\n") {
			break
		}
		if lineStart && chunk[0] != ' ' && chunk[0] != '\t' {
			if fields++; fields > mime.MaxHeaderFields {
				return nil, nil, false
			}
		}
		lineStart = true
	}
	msg, err := mail.ReadMessage(bytes.NewReader(hdr))
	if err != nil {
		return nil, nil, false
	}
	return hdr, msg.Header, true
}

// deliveryStatusRecipients returns the addresses of the Original-Recipient
// and Final-Recipient fields of a delivery-status part (RFC 3464), without
// their address type ("rfc822;").
func deliveryStatusRecipients(data []byte) []string {
	var (
		out   []string
		lines []string
	)
	for line := range strings.Lines(string(data)) {
		line = strings.TrimRight(line, "\r\n")
		if len(lines) > 0 && line != "" && (line[0] == ' ' || line[0] == '\t') {
			lines[len(lines)-1] += " " + strings.TrimSpace(line) // folded
			continue
		}
		lines = append(lines, line)
	}
	for _, line := range lines {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "original-recipient", "final-recipient":
			if _, v, ok := strings.Cut(val, ";"); ok {
				val = v
			}
			if a := jreport.Address(val); a != "" {
				out = append(out, a)
			}
		}
	}
	return out
}

// headerAddresses returns the addresses of address header fields; a field
// net/mail cannot parse is split at its commas.
func headerAddresses(fields []string) []string {
	var out []string
	for _, f := range fields {
		list, err := mail.ParseAddressList(f)
		if err == nil {
			for _, a := range list {
				out = append(out, a.Address)
			}
			continue
		}
		for piece := range strings.SplitSeq(f, ",") {
			if a := jreport.Address(piece); a != "" {
				out = append(out, a)
			}
		}
	}
	return out
}
