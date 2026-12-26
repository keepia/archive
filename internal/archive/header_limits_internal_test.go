package archive

import (
	"bufio"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/jreport/jreporttest"
	"github.com/pklnx/archivum/internal/testwait"
)

// allocated returns the MiB fn allocates. It counts the whole process: a
// test that uses it must not run in parallel with others.
func allocated(fn func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	fn()
	runtime.ReadMemStats(&b)
	return (b.TotalAlloc - a.TotalAlloc) >> 20
}

// TestParseHeadersLimits: of a header beyond the limits the fields at its
// top are kept, and the rest takes no memory. Counter-proofs: read the
// message directly (memory), or through an io.LimitReader (the header that
// is cut within a line is lost).
func TestParseHeadersLimits(t *testing.T) {
	for name, header := range map[string]string{
		"300,000 fields": strings.Repeat("a:\r\n", 300000),
		"20,000 fields":  strings.Repeat("a:\r\n", 20000),
		"over 1 MiB":     strings.Repeat("X-"+strings.Repeat("k", 300)+": v\r\n", 5000),
	} {
		var h Headers
		n := allocated(func() {
			h = ParseHeaders(strings.NewReader("Subject: kept\r\nMessage-ID: <a@x>\r\n" + header + "\r\nbody\r\n"))
		})
		if h.Subject != "kept" || h.MessageID != "a@x" || n >= 8 {
			t.Errorf("%s: subject %q, ID %q, %d MiB", name, h.Subject, h.MessageID, n)
		}
	}
}

// TestParseHeadersKeepOnlyTheFields: the headers of a batch keep in memory
// what they store, not the long fields these values were cut from or found
// in. Counter-proof: return s itself from clean.
func TestParseHeadersKeepOnlyTheFields(t *testing.T) {
	const mails = 20
	long := strings.Repeat("x", 900<<10)
	for name, raw := range map[string]string{
		"subject, one word":   "Subject: " + long,
		"subject, words":      "Subject: " + strings.Repeat("ab ", 300<<10),
		"message ID":          "Message-ID: <" + long + ">",
		"ID in References":    "References: <a@x> " + long,
		"ID in In-Reply-To":   "In-Reply-To: <a@x> " + long,
		"recipients, invalid": "To: " + strings.Repeat("\xffa", 300<<10),
	} {
		var a, b runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&a)
		out := make([]Headers, mails)
		for i := range out {
			out[i] = ParseHeaders(strings.NewReader(raw + "\r\n\r\nbody\r\n"))
		}
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&b)
		h := out[mails-1]
		if h.Subject+h.MessageID+h.To+h.InReplyTo+strings.Join(h.References, "") == "" {
			t.Errorf("%s: nothing kept", name)
		}
		if kib := (int64(b.HeapAlloc) - int64(a.HeapAlloc)) >> 10; kib > 3<<10 {
			t.Errorf("%s: %d mails keep %d KiB", name, mails, kib)
		}
	}
}

// TestStatusFlagsLimits: the same for the Status headers of an import.
// Counter-proof: read the header through an io.LimitReader.
func TestStatusFlagsLimits(t *testing.T) {
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blob, _, err := blobs.Put(strings.NewReader("Status: RO\r\n" + strings.Repeat("a:\r\n", 250000) + "\r\nbody\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	var flags []string
	n := allocated(func() { flags, err = (&Importer{Blobs: blobs}).statusFlags(blob) })
	if err != nil || !slices.Contains(flags, `\Seen`) || n >= 8 {
		t.Errorf("flags %q, %v, %d MiB", flags, err, n)
	}
}

// TestMessageIDsTrimmed: a long list gives the same references as before,
// and is never held whole. Counter-proof: drop the trimming in messageIDs.
func TestMessageIDsTrimmed(t *testing.T) {
	var bracketed, plain strings.Builder
	var all []string
	for i := range 5000 {
		id := "m" + strconv.Itoa(i) + "@x"
		all = append(all, id)
		bracketed.WriteString("<" + id + "> ")
		plain.WriteString(id + " ")
	}
	want := append([]string{all[0]}, all[len(all)-(maxReferences-1):]...)
	for _, header := range []string{bracketed.String(), plain.String()} {
		ids := messageIDs(header)
		if len(ids) > 20*maxReferences {
			t.Errorf("%d IDs held", len(ids))
		}
		if got := trimReferences(ids); !slices.Equal(got, want) {
			t.Errorf("references %q", got)
		}
	}
}

// fullReader returns bufio.ErrBufferFull again and again, as the
// quoted-printable decoder does after a long line, and ends after 100 calls.
type fullReader struct{ calls int }

func (r *fullReader) Read([]byte) (int, error) {
	if r.calls++; r.calls > 100 {
		return 0, io.EOF
	}
	return 0, bufio.ErrBufferFull
}

// TestReadMessageHeaderStopsAtError: an ErrBufferFull of the reader itself
// is an error, not a long line. Counter-proof: drop the condition on the
// chunk's length.
func TestReadMessageHeaderStopsAtError(t *testing.T) {
	r := &fullReader{}
	if _, _, ok := readMessageHeader(bufio.NewReader(r)); ok || r.calls > 1 {
		t.Errorf("ok %v after %d reads", ok, r.calls)
	}
}

// TestFindReportLongQuotedPrintableLine: the same with a whole mail, which
// made ./archivum import --exchange-reports run without end. The limit is a
// guard against that; the test waits for the result.
func TestFindReportLongQuotedPrintableLine(t *testing.T) {
	mail := "Subject: x\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: message/rfc822\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n\r\nX-A: " + strings.Repeat("a", 5000) + "\r\n\r\nbody\r\n--b--\r\n"
	done := make(chan *foundReport, 1)
	go func() { done <- findReport(strings.NewReader(mail)) }()
	select {
	case f := <-done:
		if f != nil {
			t.Error("found a report")
		}
	case <-time.After(testwait.Limit(t)):
		t.Fatal("findReport does not end")
	}
}

// TestFindReportHeaderLimits: a message with too many fields, or a media
// type that is costly to parse, is no report and takes no memory; within
// the limits the report is found. Counter-proofs: drop the count of fields,
// or parse with the standard library's ParseMediaType.
func TestFindReportHeaderLimits(t *testing.T) {
	report := jreporttest.Build(jreporttest.Fields, jreporttest.Original, "", true)
	bounce := string(jreporttest.Bounce([]string{"journal@archive.test"}, report))
	params := func(n int) string {
		var b strings.Builder
		for i := 0; b.Len() < n; i++ {
			b.WriteString(";" + strconv.FormatInt(int64(i), 36) + "*0=b")
		}
		return b.String()
	}
	const (
		outer    = "Content-Type: multipart/report"
		attached = "Content-Type: message/rfc822"
	)
	if !strings.Contains(bounce, outer) || !strings.Contains(bounce, attached) {
		t.Fatal("the bounce has other headers")
	}
	for name, c := range map[string]struct {
		msg   string
		found bool
	}{
		"9,900 fields":              {strings.Repeat("a:\r\n", 9900) + bounce, true},
		"200,000 fields":            {strings.Repeat("a:\r\n", 200000) + bounce, false},
		"report of 200,000 fields":  {strings.Repeat("a:\r\n", 200000) + string(report), false},
		"Content-Type of 60 KiB":    {strings.Replace(bounce, outer, outer+params(60<<10), 1), true},
		"Content-Type of 1,000 KiB": {strings.Replace(bounce, outer, outer+params(1000<<10), 1), false},
		"attached, 1,000 KiB":       {strings.Replace(bounce, attached, attached+params(1000<<10), 1), false},
	} {
		var f *foundReport
		n := allocated(func() { f = findReport(strings.NewReader(c.msg)) })
		if (f != nil) != c.found || n >= 32 {
			t.Errorf("%s: found %v, %d MiB", name, f != nil, n)
		}
	}
}
