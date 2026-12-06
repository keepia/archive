package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The records inside sealed values (#22, part 1b) decode to what was
// encoded, also with empty and non-ASCII items; a record of another
// version, cut short, with a list count beyond its bytes, a flag other
// than 0 or 1, or trailing bytes is refused with errRecord.
// Counter-proof: drop the trailing-bytes check in recordReader.done: the
// test fails at "trailing".
func TestContentRecords(t *testing.T) {
	m := messageContent{Subject: "zäq Betreff", From: "", To: "a@example.com", Cc: "b@example.com\nc",
		AttachmentNames: []string{"Rechnung.pdf", ""}, MessageID: "m@example.com", InReplyTo: "r@example.com",
		ReferenceIDs: nil, ThreadID: "t", Preview: preview(strings.Repeat("ä", 300))}
	got, err := decodeMessageContent(m.encode())
	if err != nil || fmt.Sprintf("%q", got) != fmt.Sprintf("%q", m) {
		t.Fatalf("message: %q %v", got, err)
	}
	if n := len([]rune(m.Preview)); n != previewRunes {
		t.Fatalf("preview of %d characters", n)
	}
	for _, a := range []attachmentContent{{Filename: "zæq.pdf", HasText: true, Text: "Text"}, {Filename: "leer.pdf"}} {
		got, err := decodeAttachmentContent(a.encode())
		if err != nil || got != a {
			t.Fatalf("attachment: %+v %v", got, err)
		}
	}
	e := envelopeContent{MailFrom: "a@example.com", RcptTo: []string{"b@example.com", "zýq@example.com"}, HELO: "mx"}
	ge, err := decodeEnvelopeContent(e.encode())
	if err != nil || fmt.Sprint(ge) != fmt.Sprint(e) {
		t.Fatalf("envelope: %+v %v", ge, err)
	}

	valid := e.encode()
	for what, b := range map[string][]byte{
		"empty":      nil,
		"version":    append([]byte{2}, valid[1:]...),
		"short":      valid[:len(valid)-1],
		"trailing":   append(append([]byte{}, valid...), 0),
		"list count": {1, 0, 200, 1, 'a'},
		"length":     {1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
	} {
		if _, err := decodeEnvelopeContent(b); !errors.Is(err, errRecord) {
			t.Errorf("%s: %v", what, err)
		}
	}
	bad := (&attachmentContent{Filename: "x", Text: "y"}).encode()
	bad[3] = 2 // the flag
	if _, err := decodeAttachmentContent(bad); !errors.Is(err, errRecord) {
		t.Errorf("flag: %v", err)
	}
}
