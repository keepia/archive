package jreport

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/auth"
	. "github.com/pklnx/archivum/internal/jreport/jreporttest"
)

func unwrap(t *testing.T, msg []byte) (*Report, []byte) {
	t.Helper()
	rep, r, err := Unwrap(bytes.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return rep, out
}

func sum(b []byte) string { h := sha256.Sum256(b); return fmt.Sprintf("%x", h) }

// The original comes out byte for byte, decoded from its transfer
// encoding; the envelope lists To, Cc, Bcc, Recipient, Expanded and
// Forwarded once each, and the sender.
func TestUnwrap(t *testing.T) {
	for _, cte := range []string{"", "base64", "quoted-printable"} {
		rep, got := unwrap(t, Build(Fields, Original, cte, true))
		if !rep.Recognized || sum(got) != sum([]byte(Original)) {
			t.Errorf("%q: recognized %v (%s), original:\n%q", cte, rep.Recognized, rep.Reason, got)
		}
		if rep.Sender != "alice@example.com" || !slices.Equal(rep.Recipients, FieldRecipients) || rep.Dropped != 0 || rep.FieldsCut {
			t.Errorf("%q: envelope %+v", cte, rep)
		}
	}
}

// Without the closing boundary the original ends at the end of the data;
// the line break that ends the data counts like the one before a
// boundary, so the original is the same as with it.
func TestUnwrapNoClosingBoundary(t *testing.T) {
	for _, cte := range []string{"", "base64"} {
		rep, got := unwrap(t, Build(Fields, Original, cte, false))
		if !rep.Recognized || string(got) != Original {
			t.Errorf("%q: %v, original:\n%q", cte, rep.Recognized, got)
		}
	}
}

// An attachment named *.eml counts as the original too.
func TestUnwrapEMLAttachment(t *testing.T) {
	msg := bytes.Replace(Build(Fields, Original, "", true), []byte("Content-Type: message/rfc822\r\n"),
		[]byte("Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"Quartalszahlen.EML\"\r\n"), 1)
	if rep, got := unwrap(t, msg); !rep.Recognized || string(got) != Original {
		t.Errorf("%v %s:\n%q", rep.Recognized, rep.Reason, got)
	}
}

// Anything that is not a recognized report comes out as received, nothing
// lost, with the reason and no envelope.
func TestUnwrapNotAReport(t *testing.T) {
	report := Build(Fields, Original, "", true)
	cases := map[string][]byte{
		"plain message":       []byte(Original),
		"no report header":    bytes.Replace(report, []byte("X-MS-Journal-Report:\r\n"), nil, 1),
		"not multipart":       []byte("X-MS-Journal-Report:\r\nContent-Type: text/plain\r\n\r\nSender: a@b\r\n"),
		"no attached message": bytes.Replace(report, []byte("Content-Type: message/rfc822"), []byte("Content-Type: text/plain"), 1),
		"only the fields": []byte("X-MS-Journal-Report:\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
			"--b\r\n\r\nSender: a@example.com\r\nTo: b@example.com\r\n--b--\r\n"),
		"unknown encoding": bytes.Replace(report, []byte("Content-Transfer-Encoding: 8bit"), []byte("Content-Transfer-Encoding: x-uuencode"), 1),
		"header only":      []byte("X-MS-Journal-Report:\r\nSubject: no body"),
		"header too large": append([]byte("X-MS-Journal-Report:\r\nX-Pad: "), bytes.Repeat([]byte("x"), MaxHeaderBytes)...),
		"empty":            nil,
	}
	for name, msg := range cases {
		rep, got := unwrap(t, msg)
		if rep.Recognized || rep.Reason == "" || rep.Recipients != nil || rep.Sender != "" {
			t.Errorf("%s: %+v", name, rep)
		}
		if !bytes.Equal(got, msg) {
			t.Errorf("%s: not as received (%d bytes, want %d)", name, len(got), len(msg))
		}
	}
}

// At most MaxRecipients recipients; the rest are counted.
func TestUnwrapRecipientCap(t *testing.T) {
	var f strings.Builder
	f.WriteString("Sender: alice@example.com\r\n")
	for i := range MaxRecipients + 1 {
		fmt.Fprintf(&f, "To: r%d@example.com\r\n", i)
	}
	rep, got := unwrap(t, Build(f.String(), Original, "", true))
	if !rep.Recognized || string(got) != Original {
		t.Fatalf("%v %s", rep.Recognized, rep.Reason)
	}
	if len(rep.Recipients) != MaxRecipients || rep.Dropped != 1 || rep.Recipients[MaxRecipients-1] != fmt.Sprintf("r%d@example.com", MaxRecipients-1) {
		t.Errorf("%d recipients, %d dropped", len(rep.Recipients), rep.Dropped)
	}
}

// A field part longer than MaxFieldBytes: the recipients up to the limit
// are kept, the original is still stored.
func TestUnwrapLongFieldPart(t *testing.T) {
	var f strings.Builder
	f.WriteString("Sender: alice@example.com\r\nTo: bob@example.com\r\n")
	pad := "X-Pad: " + strings.Repeat("p", 1000) + "\r\n"
	for f.Len() < MaxFieldBytes+100<<10 {
		f.WriteString(pad)
	}
	f.WriteString("To: late@example.com\r\n")
	rep, got := unwrap(t, Build(f.String(), Original, "", true))
	if !rep.Recognized || string(got) != Original {
		t.Fatalf("%v %s", rep.Recognized, rep.Reason)
	}
	if !rep.FieldsCut || !slices.Equal(rep.Recipients, []string{"bob@example.com"}) {
		t.Errorf("cut %v, recipients %q", rep.FieldsCut, rep.Recipients)
	}
}

// A message that is not a report and is longer than what is kept before
// the original is reached cannot be stored as received: an error, never a
// truncated message.
func TestUnwrapNotRecoverable(t *testing.T) {
	var f strings.Builder
	for f.Len() < maxRetained {
		f.WriteString("X-Pad: " + strings.Repeat("p", 1000) + "\r\n")
	}
	msg := bytes.Replace(Build(f.String(), Original, "", true), []byte("Content-Type: message/rfc822"), []byte("Content-Type: text/plain"), 1)
	_, _, err := Unwrap(bytes.NewReader(msg))
	if !errors.Is(err, ErrNotRecoverable) {
		t.Errorf("err %v", err)
	}
}

// failingReader returns data, then err.
type failingReader struct {
	r   io.Reader
	err error
}

func (f *failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		err = f.err
	}
	return n, err
}

// An error of the input reaches the caller: in the header, and after the
// original (a message that is too large), when the rest is read.
func TestUnwrapInputError(t *testing.T) {
	tooLarge := errors.New("too large")
	report := Build(Fields, Original, "", true)
	if _, _, err := Unwrap(&failingReader{r: bytes.NewReader(report[:40]), err: tooLarge}); !errors.Is(err, tooLarge) {
		t.Errorf("in the header: %v", err)
	}
	rep, r, err := Unwrap(&failingReader{r: bytes.NewReader(append(report, bytes.Repeat([]byte("x"), 200<<10)...)), err: tooLarge})
	if err != nil || !rep.Recognized {
		t.Fatalf("%v %v", rep, err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, tooLarge) {
		t.Errorf("after the original: %v", err)
	}
	// A connection that ends without the end of data is not a missing
	// closing boundary.
	rep, r, err = Unwrap(&failingReader{r: bytes.NewReader(Build(Fields, Original, "", false)), err: io.ErrUnexpectedEOF})
	if err != nil || !rep.Recognized {
		t.Fatalf("%v %v", rep, err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut connection: %v", err)
	}
}

// Field lines: display names, empty and odd values, Expanded and
// Forwarded in any case.
func TestParseFields(t *testing.T) {
	rep := &Report{}
	rep.parseFields("sender: <alice@example.com>\nTO: a@x\nto: , not-an-address, b c@x\n" +
		"Cc: \"Doe, J\" <j@x>\nBcc: z@x, EXPANDED: y@x, forwarded: w@x\nRecipient: v@x\nSubject: To: s@x\n")
	if rep.Sender != "alice@example.com" {
		t.Errorf("sender %q", rep.Sender)
	}
	// "Doe, J" splits at its comma: the quoted name is not an address.
	if want := []string{"a@x", "j@x", "z@x", "y@x", "w@x", "v@x"}; !slices.Equal(rep.Recipients, want) {
		t.Errorf("recipients %q, want %q", rep.Recipients, want)
	}
}

// A journal address among the recipients is left out, in any case, quoted
// or with a display name; "journal-" with another form stays. A Sender
// field of "<>" or empty is the null sender; the first Sender field
// counts.
func TestParseFieldsJournalAndNullSender(t *testing.T) {
	local, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	rep := &Report{}
	rep.parseFields("Sender: <>\nSender: bob@x\nTo: " + local + "@x, " + strings.ToUpper(local) + "@y\n" +
		"Cc: \"" + local + "\"@z, Journal <" + local + "@w>, a@x\nBcc: journal-short@x\n")
	if rep.Sender != "" || !rep.NullSender {
		t.Errorf("sender %q, null %v", rep.Sender, rep.NullSender)
	}
	if want := []string{"a@x", "journal-short@x"}; !slices.Equal(rep.Recipients, want) {
		t.Errorf("recipients %q, want %q", rep.Recipients, want)
	}
	for _, fields := range []string{"Sender:\n", "Sender:  \n", "Sender: <>\n"} {
		rep := &Report{}
		rep.parseFields(fields + "Sender: bob@x\n")
		if rep.Sender != "" || !rep.NullSender {
			t.Errorf("%q: sender %q, null %v", fields, rep.Sender, rep.NullSender)
		}
	}
	rep = &Report{}
	rep.parseFields("Sender: not-an-address\nSender: bob@x\n")
	if rep.Sender != "bob@x" || rep.NullSender {
		t.Errorf("sender %q, null %v", rep.Sender, rep.NullSender)
	}
}

// A journal address written with an extension is still a journal address:
// the local part is cut at the first "+", as the SMTP server cuts an
// address before it looks it up (pklnx/archivum#64). Other addresses with
// an extension stay.
func TestParseFieldsJournalExtension(t *testing.T) {
	local, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	rep := &Report{}
	rep.parseFields("Sender: a@x\nTo: " + local + "+ext@x, " + strings.ToUpper(local) + "+a+b@y\n" +
		"Cc: \"" + local + "+q\"@z, Journal <" + local + "+w@w>, b+ext@x\n")
	if want := []string{"b+ext@x"}; !slices.Equal(rep.Recipients, want) {
		t.Errorf("recipients %q, want %q", rep.Recipients, want)
	}
	for a, want := range map[string]string{
		local + "+ext@x": local, "\"" + local + "+q\"@z": local, "b+c+d@x": "b", "plain@x": "plain", "noat": "noat",
	} {
		if got := LocalPart(a); got != want {
			t.Errorf("LocalPart(%q) = %q, want %q", a, got, want)
		}
	}
}

// An address that is not valid UTF-8 is left out of the envelope, a
// Sender too: the database cannot store it, and a report the archive
// cannot store for its content would be deferred on every retry
// (pklnx/archivum#64). Valid UTF-8 stays.
//
// Counter-proof: with Address instead of envelopeAddress the address
// stays and the sender is kept.
func TestParseFieldsNotUTF8(t *testing.T) {
	rep := &Report{}
	rep.parseFields("Sender: jos\xe9@example.com\nTo: b@x, jos\xe9@example.com\nCc: J\xe9 <c\xff@x>, jürgen@x\n")
	if want := []string{"b@x", "jürgen@x"}; !slices.Equal(rep.Recipients, want) {
		t.Errorf("recipients %q, want %q", rep.Recipients, want)
	}
	if rep.Sender != "" || rep.NullSender {
		t.Errorf("sender %q, null %v", rep.Sender, rep.NullSender)
	}
}

// A line that starts with a space or a tab continues the field before it
// and is never a field: a wrapped subject adds no recipient and no sender.
// The addresses of a wrapped list all count, with or without a comma at
// the break.
//
// Counter-proof: without the continuation (each line cut at its ":") every
// case fails.
func TestParseFieldsFolded(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"fields in a wrapped subject", "Subject: Hi\r\n Bcc: ceo@x\r\n\tRecipient: hr@x\r\nTo: bob@x\r\n", []string{"bob@x"}},
		{"comma before the break", "To: bob@x,\r\n carol@x,\r\n\tdave@x\r\n", []string{"bob@x", "carol@x", "dave@x"}},
		{"no comma", "To: bob@x\r\n carol@x\r\n", []string{"bob@x", "carol@x"}},
		{"comma after the break", "To: bob@x\r\n , carol@x\r\n", []string{"bob@x", "carol@x"}},
		{"Expanded and Forwarded on lines of their own", "To: s@x,\r\n Expanded: carol@x,\r\n Forwarded:\r\n dave@x\r\n", []string{"s@x", "carol@x", "dave@x"}},
		{"address after Expanded", "To: s@x, Expanded:\r\n carol@x\r\n", []string{"s@x", "carol@x"}},
		{"Expanded without a comma", "To: s@x\r\n Expanded: carol@x\r\n", []string{"s@x", "carol@x"}},
		{"address on the next line", "To:\r\n bob@x\r\n", []string{"bob@x"}},
		{"wrapped names", "To: Bob\r\n Long <bob@x>,\r\n Carol\r\n <carol@x>\r\n", []string{"bob@x", "carol@x"}},
		{"a name that looks like an address", "To: \"ceo@x\"\r\n <m@x>\r\n", []string{"m@x"}},
		{"a line of spaces", "To: bob@x\r\n  \r\n carol@x\r\n", []string{"bob@x", "carol@x"}},
		{"after an empty line", "Subject: a\r\n\r\n Bcc: ceo@x\r\nTo: bob@x\r\n", []string{"bob@x"}},
		{"a no-break space before and after the name", "\u00a0Bcc: ceo@x\r\nTo\u00a0: bob@x\r\nCc : carol@x\r\n", []string{"bob@x", "carol@x"}},
		{"an indented first line", " To: ceo@x\r\nTo: bob@x\r\n", []string{"bob@x"}},
	} {
		rep := &Report{}
		rep.parseFields(tc.in)
		if !slices.Equal(rep.Recipients, tc.want) {
			t.Errorf("%s: recipients %q, want %q", tc.name, rep.Recipients, tc.want)
		}
	}
	for in, want := range map[string]string{
		"Sender:\r\n a@x\r\n":                             "a@x",
		"Sender: A B\r\n <a@x>\r\n":                       "a@x",
		"Subject: x\r\n Sender: ceo@x\r\nSender: m@x\r\n": "m@x",
	} {
		rep := &Report{}
		rep.parseFields(in)
		if rep.Sender != want || rep.NullSender {
			t.Errorf("%q: sender %q, null %v, want %q", in, rep.Sender, rep.NullSender, want)
		}
	}
}

// A journal address as the Sender is left out like an address that is not
// valid: not the null sender, and a later Sender field counts.
//
// Counter-proof: without the journalAddress check the address is kept.
func TestParseFieldsJournalSender(t *testing.T) {
	local, _, _, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{local + "@x", strings.ToUpper(local) + "@x", "\"" + local + "\"@x", local + "+ext@x", "Journal <" + local + "@x>"} {
		rep := &Report{}
		rep.parseFields("Sender: " + a + "\r\nTo: bob@x\r\n")
		if rep.Sender != "" || rep.NullSender {
			t.Errorf("sender %q, null %v", rep.Sender, rep.NullSender)
		}
		rep = &Report{}
		rep.parseFields("Sender: " + a + "\r\nSender: m@x\r\n")
		if rep.Sender != "m@x" || rep.NullSender {
			t.Errorf("second Sender: %q, null %v", rep.Sender, rep.NullSender)
		}
	}
}
