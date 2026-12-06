package store

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The plaintext inside a sealed value (#22) is a record: a version byte,
// then its items in a fixed order, each string as its length (uvarint)
// and its bytes, each list as its count (uvarint) and its strings, each
// flag as one byte (0 or 1). docs/development/architecture.md, "Content
// encryption", lists the items of each record.
const recordVersion = 1

// errRecord: a record that opened but does not decode. It names nothing
// of its content.
var errRecord = errors.New("sealed record is malformed")

type record struct{ b []byte }

func newRecord(size int) *record {
	r := &record{b: make([]byte, 0, size+16)}
	r.b = append(r.b, recordVersion)
	return r
}

func (r *record) str(s string) *record {
	r.b = binary.AppendUvarint(r.b, uint64(len(s)))
	r.b = append(r.b, s...)
	return r
}

func (r *record) list(l []string) *record {
	r.b = binary.AppendUvarint(r.b, uint64(len(l)))
	for _, s := range l {
		r.str(s)
	}
	return r
}

func (r *record) flag(v bool) *record {
	if v {
		r.b = append(r.b, 1)
	} else {
		r.b = append(r.b, 0)
	}
	return r
}

type recordReader struct {
	b   []byte
	err error
}

func readRecord(b []byte) *recordReader {
	if len(b) == 0 || b[0] != recordVersion {
		return &recordReader{err: fmt.Errorf("%w: unknown version", errRecord)}
	}
	return &recordReader{b: b[1:]}
}

func (r *recordReader) fail() {
	if r.err == nil {
		r.err = errRecord
	}
	r.b = nil
}

func (r *recordReader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	n, k := binary.Uvarint(r.b)
	if k <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[k:]
	return n
}

func (r *recordReader) str() string {
	n := r.uvarint()
	if r.err != nil {
		return ""
	}
	if n > uint64(len(r.b)) {
		r.fail()
		return ""
	}
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

func (r *recordReader) list() []string {
	n := r.uvarint()
	if r.err != nil {
		return nil
	}
	// Every string takes at least one byte: a count above the rest is
	// malformed, and never allocates.
	if n > uint64(len(r.b)) {
		r.fail()
		return nil
	}
	out := make([]string, 0, n)
	for range n {
		out = append(out, r.str())
	}
	return out
}

func (r *recordReader) flag() bool {
	if r.err != nil {
		return false
	}
	if len(r.b) == 0 || r.b[0] > 1 {
		r.fail()
		return false
	}
	v := r.b[0] == 1
	r.b = r.b[1:]
	return v
}

// done is the reader's error, and an error if bytes are left over.
func (r *recordReader) done() error {
	if r.err == nil && len(r.b) != 0 {
		r.err = fmt.Errorf("%w: trailing bytes", errRecord)
	}
	return r.err
}

// previewRunes is the length of the preview in sealed_meta: the start of
// the body that lists show without a query.
const previewRunes = 240

// preview returns the first previewRunes characters of body.
func preview(body string) string {
	n := 0
	for i := range body {
		if n == previewRunes {
			return body[:i]
		}
		n++
	}
	return body
}

// messageContent is the record in a message row's sealed_meta: the
// content of its plaintext columns subject, from_addr, to_addr, cc_addr,
// attachment_names, message_id, in_reply_to, reference_ids and thread_id,
// and the preview. The body text is sealed apart (sealed_body).
type messageContent struct {
	Subject, From, To, Cc string
	AttachmentNames       []string
	MessageID, InReplyTo  string
	ReferenceIDs          []string
	ThreadID, Preview     string
}

func contentOf(m *MessageMeta) messageContent {
	return messageContent{
		Subject: m.Subject, From: m.From, To: m.To, Cc: m.Cc, AttachmentNames: m.AttachmentNames,
		MessageID: m.MessageID, InReplyTo: m.InReplyTo, ReferenceIDs: m.ReferenceIDs, ThreadID: m.ThreadID,
		Preview: preview(m.BodyText),
	}
}

func (c messageContent) encode() []byte {
	r := newRecord(len(c.Subject) + len(c.From) + len(c.To) + len(c.Cc) + len(c.Preview) + 256)
	return r.str(c.Subject).str(c.From).str(c.To).str(c.Cc).list(c.AttachmentNames).
		str(c.MessageID).str(c.InReplyTo).list(c.ReferenceIDs).str(c.ThreadID).str(c.Preview).b
}

func decodeMessageContent(b []byte) (messageContent, error) {
	r := readRecord(b)
	c := messageContent{
		Subject: r.str(), From: r.str(), To: r.str(), Cc: r.str(), AttachmentNames: r.list(),
		MessageID: r.str(), InReplyTo: r.str(), ReferenceIDs: r.list(), ThreadID: r.str(), Preview: r.str(),
	}
	if err := r.done(); err != nil {
		return messageContent{}, err
	}
	return c, nil
}

// attachmentContent is the record in a sealed attachment text: its file
// name and, for the statuses ok and truncated, its text.
type attachmentContent struct {
	Filename string
	HasText  bool
	Text     string
}

func (c attachmentContent) encode() []byte {
	return newRecord(len(c.Filename) + len(c.Text) + 8).str(c.Filename).flag(c.HasText).str(c.Text).b
}

func decodeAttachmentContent(b []byte) (attachmentContent, error) {
	r := readRecord(b)
	c := attachmentContent{Filename: r.str(), HasText: r.flag(), Text: r.str()}
	return c, r.done()
}

// envelopeContent is the record in a sealed envelope: MAIL FROM, the
// recipients and HELO.
type envelopeContent struct {
	MailFrom string
	RcptTo   []string
	HELO     string
}

func (c envelopeContent) encode() []byte {
	size := len(c.MailFrom) + len(c.HELO) + 16
	for _, r := range c.RcptTo {
		size += len(r) + 2
	}
	return newRecord(size).str(c.MailFrom).list(c.RcptTo).str(c.HELO).b
}

func decodeEnvelopeContent(b []byte) (envelopeContent, error) {
	r := readRecord(b)
	c := envelopeContent{MailFrom: r.str(), RcptTo: r.list(), HELO: r.str()}
	return c, r.done()
}
