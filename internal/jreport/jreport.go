// Package jreport unwraps Exchange Online journal reports
// (pklnx/archivum#21). A report is a message of its own: a header with
// X-MS-Journal-Report, a text part with one field per line (Sender, To,
// Cc, Bcc, Recipient, with Expanded and Forwarded after a comma), and the
// original message attached as message/rfc822. The archive stores the
// original, byte for byte, with the report's fields as its envelope.
//
// Unwrap streams: it holds the report's header (at most 1 MiB) and its
// field part (at most 1 MiB) in memory, then hands out the original as it
// arrives. mime/multipart reads each part's own header up to 10 MiB, and
// the attached message's part header stays held while the original
// streams: about 10 MiB per report at worst, plus up to about 10 MiB for a
// moment while a part header is read. The report's header may have at most
// 10,000 fields, and a media type of 64 KiB: parsing a longer one would
// take many times its size. The SMTP server and the import of reports from
// the alternate journaling mailbox use the same code.
package jreport

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/mime"
)

// Limits of one report.
const (
	// MaxRecipients is how many envelope recipients a report gives at
	// most; the rest are left out and counted.
	MaxRecipients = 10000
	// MaxHeaderBytes bounds the report's header.
	MaxHeaderBytes = 1 << 20
	// MaxFieldBytes bounds the field part that is read; the rest of it is
	// skipped.
	MaxFieldBytes = 1 << 20
	// maxRetained bounds the bytes kept until the original is found, so
	// that a message that is not a report can be stored as received: the
	// header, the field part and the part headers, with room to spare.
	maxRetained = MaxHeaderBytes + MaxFieldBytes + 1<<20
	// maxAddress bounds one address from the field part.
	maxAddress = 512
)

// JournalReportHeader marks a journal report Exchange Online delivered.
const JournalReportHeader = "X-MS-Journal-Report"

// Report is what Unwrap found.
type Report struct {
	// Recognized tells that the reader returned by Unwrap is the
	// original message; otherwise it is the message as received, and
	// Reason says why.
	Recognized bool
	Reason     string
	// Sender and Recipients are the envelope from the report's fields:
	// To, Cc, Bcc and Recipient, with the Expanded and Forwarded
	// addresses, once each (case ignored), in the order of the report;
	// never a journal address, and never an address that is not valid
	// UTF-8: the envelope cannot hold one, so it is left out. A Sender
	// left out for either reason is "", with NullSender false.
	Sender     string
	Recipients []string
	// NullSender tells that the report's Sender field is empty or "<>",
	// the null sender of a bounce: the original had no sender, and Sender
	// is "".
	NullSender bool
	// Dropped counts the recipients left out above MaxRecipients.
	Dropped int
	// FieldsCut tells that the field part was longer than MaxFieldBytes;
	// what came after was not read for recipients.
	FieldsCut bool
}

// ErrNotRecoverable is returned when a message is not a report the
// archive recognizes and more than the retained bytes were read before
// that was clear (a field part of several MiB), so it cannot be stored as
// received. The SMTP server answers 451; nothing is stored.
var ErrNotRecoverable = errors.New("not a journal report the archive recognizes, and too long to store as received")

// Unwrap reads the start of r. For a journal report it returns the
// report's envelope and a reader of the original message, decoded from
// its transfer encoding; reading it to its end also reads (and drops)
// the rest of r, so that errors of r, such as a message that is too large,
// reach the caller. For any other message it returns a Report that is not
// Recognized and a reader of r as received, nothing lost. An error of r
// before the original is reached is returned as is.
func Unwrap(r io.Reader) (*Report, io.Reader, error) {
	src := &source{r: r, recording: true}
	br := bufio.NewReaderSize(src, 64<<10)
	rep := &Report{}

	hdr, err := readHeader(br)
	if err != nil {
		if src.err != nil && !errors.Is(src.err, io.EOF) {
			return rep, nil, src.err
		}
		return src.fallback(rep, err.Error())
	}
	msg, err := mail.ReadMessage(bytes.NewReader(hdr))
	if err != nil {
		return src.fallback(rep, "unreadable header")
	}
	if _, ok := msg.Header[textproto.CanonicalMIMEHeaderKey(JournalReportHeader)]; !ok {
		return src.fallback(rep, "no "+JournalReportHeader+" header")
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" || params["boundary"] == "" {
		return src.fallback(rep, "not multipart/mixed")
	}
	mr := multipart.NewReader(br, params["boundary"])

	fields, err := mr.NextPart()
	if err != nil {
		return src.check(rep, "no field part")
	}
	if err := rep.readFields(fields); err != nil {
		return src.check(rep, "unreadable field part")
	}
	orig, err := mr.NextPart()
	if err != nil {
		return src.check(rep, "no attached message")
	}
	if !isOriginal(orig.Header) {
		return src.check(rep, "the second part is not message/rfc822")
	}
	var body io.Reader = &part{p: orig, src: src}
	switch cte := strings.ToLower(strings.TrimSpace(orig.Header.Get("Content-Transfer-Encoding"))); cte {
	case "", "7bit", "8bit", "binary":
		// quoted-printable is decoded by multipart already
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	default:
		return src.check(rep, "unknown transfer encoding of the attached message")
	}
	if src.err != nil && !errors.Is(src.err, io.EOF) {
		return rep, nil, src.err
	}
	src.stopRecording()
	rep.Recognized = true
	return rep, &original{body: body, src: src}, nil
}

// readHeader returns the header up to and with the blank line.
func readHeader(br *bufio.Reader) ([]byte, error) {
	var hdr []byte
	lineStart, fields := true, 0
	for {
		chunk, err := br.ReadSlice('\n')
		hdr = append(hdr, chunk...)
		if len(hdr) > MaxHeaderBytes {
			return nil, errors.New("header larger than 1 MiB")
		}
		if errors.Is(err, bufio.ErrBufferFull) && len(chunk) > 0 {
			lineStart = false
			continue
		}
		if err != nil {
			return nil, errors.New("no end of header")
		}
		if lineStart && (string(chunk) == "\r\n" || string(chunk) == "\n") {
			return hdr, nil
		}
		if lineStart && chunk[0] != ' ' && chunk[0] != '\t' {
			if fields++; fields > mime.MaxHeaderFields {
				return nil, errors.New("header of more than 10,000 fields")
			}
		}
		lineStart = true
	}
}

// isOriginal tells whether a part is the attached message: message/rfc822,
// or an attachment named *.eml.
func isOriginal(h textproto.MIMEHeader) bool {
	mt, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
	if mt == "message/rfc822" {
		return true
	}
	name := params["name"]
	if _, dp, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil && dp["filename"] != "" {
		name = dp["filename"]
	}
	return strings.HasSuffix(strings.ToLower(name), ".eml")
}

// readFields parses the field part: at most MaxFieldBytes of it, the rest
// is read and dropped.
func (rep *Report) readFields(p *multipart.Part) error {
	var r io.Reader = p
	if strings.EqualFold(strings.TrimSpace(p.Header.Get("Content-Transfer-Encoding")), "base64") {
		r = base64.NewDecoder(base64.StdEncoding, p)
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxFieldBytes+1))
	if err != nil {
		return err
	}
	if len(data) > MaxFieldBytes {
		rep.FieldsCut = true
		data = data[:MaxFieldBytes]
		// The last line may be cut: leave it out.
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			data = data[:i]
		}
		if _, err := io.Copy(io.Discard, p); err != nil {
			return err
		}
	}
	rep.parseFields(string(data))
	return nil
}

// parseFields takes the sender and the recipients from the field lines.
// A line that starts with a space or a tab continues the field before it
// and is never a field itself: Exchange wraps long lines, and the sender
// of a message chooses its subject. A journal address is left out, as the
// sender too: it is a secret and never stored in an envelope
// (docs/reference/security.md).
func (rep *Report) parseFields(text string) {
	seen := map[string]bool{}
	add := func(a string) {
		if a == "" || journalAddress(a) {
			return
		}
		key := strings.ToLower(a)
		if seen[key] {
			return
		}
		seen[key] = true
		if len(rep.Recipients) >= MaxRecipients {
			rep.Dropped++
			return
		}
		rep.Recipients = append(rep.Recipients, a)
	}
	field := func(key string, lines []string) {
		switch key {
		case "sender":
			if rep.Sender != "" || rep.NullSender {
				return
			}
			v := strings.TrimSpace(strings.Join(lines, " "))
			if v == "" || v == "<>" {
				rep.NullSender = true
			} else if a := envelopeAddress(v); !journalAddress(a) {
				rep.Sender = a
			}
		case "to", "cc", "bcc", "recipient":
			for piece := range strings.SplitSeq(joinList(lines), ",") {
				if k, v, ok := strings.Cut(piece, ":"); ok {
					switch strings.ToLower(strings.TrimSpace(k)) {
					case "expanded", "forwarded":
						piece = v
					}
				}
				add(envelopeAddress(piece))
			}
		}
	}
	// The field read last: its name, "" for none, and its lines.
	var (
		key   string
		lines []string
	)
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if key != "" {
				lines = append(lines, strings.TrimSpace(line))
			}
			continue
		}
		field(key, lines)
		name, val, ok := strings.Cut(line, ":")
		if !ok {
			name = ""
		}
		key = strings.ToLower(strings.TrimRightFunc(name, unicode.IsSpace))
		lines = append(lines[:0], val)
	}
	field(key, lines)
}

// joinList joins the lines of a wrapped address list. A line break ends an
// address as a comma does, unless the next line starts with "<": then it
// continues "Name <address>".
func joinList(lines []string) string {
	var b strings.Builder
	for i, l := range lines {
		switch {
		case i == 0:
		case strings.HasPrefix(l, "<"):
			b.WriteByte(' ')
		default:
			b.WriteByte(',')
		}
		b.WriteString(l)
	}
	return b.String()
}

// envelopeAddress is Address for the envelope: "" also for an address
// that is not valid UTF-8, which the database cannot store.
func envelopeAddress(s string) string {
	if a := Address(s); utf8.ValidString(a) {
		return a
	}
	return ""
}

// journalAddress tells whether a's local part (LocalPart) is a journal
// address's (auth.ValidJournalLocalPart; no lookup).
func journalAddress(a string) bool { return auth.ValidJournalLocalPart(LocalPart(a)) }

// LocalPart returns the local part of the address a as a journal address
// is compared: without the quotes of a quoted one, and cut at the first
// "+", so that a journal address written with an extension
// (journal-…+x@host) still counts as one. Its case is kept.
func LocalPart(a string) string {
	local := a
	if at := strings.LastIndexByte(a, '@'); at >= 0 {
		local = a[:at]
	}
	if len(local) >= 2 && local[0] == '"' && local[len(local)-1] == '"' {
		local = local[1 : len(local)-1]
	}
	if plus := strings.IndexByte(local, '+'); plus >= 0 {
		local = local[:plus]
	}
	return local
}

// Address returns the address in s ("a@b" or "Name <a@b>"), or "" when s
// holds none.
func Address(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '<'); i >= 0 {
		if j := strings.IndexByte(s[i:], '>'); j > 0 {
			s = strings.TrimSpace(s[i+1 : i+j])
		}
	}
	if len(s) > maxAddress || !strings.Contains(s, "@") {
		return ""
	}
	for _, c := range s {
		if c <= ' ' || c == 0x7f || c == '<' || c == '>' || c == ',' {
			return ""
		}
	}
	return s
}

// source reads the message and keeps what it read until the original is
// found, so that a message that turns out not to be a report is stored as
// received.
type source struct {
	r         io.Reader
	err       error // the first error of r, io.EOF included
	recording bool
	over      bool // more than maxRetained was read: nothing kept
	kept      []byte
}

func (s *source) Read(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.r.Read(p)
	if s.recording && n > 0 {
		if len(s.kept)+n > maxRetained {
			s.recording, s.over, s.kept = false, true, nil
		} else {
			s.kept = append(s.kept, p[:n]...)
		}
	}
	if err != nil {
		s.err = err
	}
	return n, err
}

func (s *source) stopRecording() { s.recording, s.kept = false, nil }

// fallback returns the message as received: what was read, then the rest.
func (s *source) fallback(rep *Report, reason string) (*Report, io.Reader, error) {
	rep.Recognized, rep.Reason = false, reason
	rep.Sender, rep.NullSender, rep.Recipients, rep.Dropped, rep.FieldsCut = "", false, nil, 0, false
	if s.over {
		return rep, nil, fmt.Errorf("%w: %s", ErrNotRecoverable, reason)
	}
	kept := s.kept
	s.recording, s.kept = false, nil
	return rep, io.MultiReader(bytes.NewReader(kept), s), nil
}

// check returns an error of r as is, and falls back otherwise.
func (s *source) check(rep *Report, reason string) (*Report, io.Reader, error) {
	if s.err != nil && !errors.Is(s.err, io.EOF) {
		return rep, nil, s.err
	}
	return s.fallback(rep, reason)
}

// part reads the attached message's part. A missing closing boundary ends
// it at the end of the data: multipart reports that as
// io.ErrUnexpectedEOF, which counts only when r itself ended cleanly.
type part struct {
	p   *multipart.Part
	src *source
}

func (p *part) Read(b []byte) (int, error) {
	n, err := p.p.Read(b)
	if errors.Is(err, io.ErrUnexpectedEOF) && errors.Is(p.src.err, io.EOF) {
		err = io.EOF
	}
	return n, err
}

// original is the attached message; at its end, the rest of the report
// is read and dropped, so that an error of r (too large) still counts.
type original struct {
	body io.Reader
	src  *source
	done bool
}

func (o *original) Read(b []byte) (int, error) {
	if o.done {
		return 0, io.EOF
	}
	n, err := o.body.Read(b)
	if err == io.EOF {
		if _, derr := io.Copy(io.Discard, o.src); derr != nil {
			return n, derr
		}
		o.done = true
	}
	return n, err
}
