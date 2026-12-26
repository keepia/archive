package jreport

import (
	"bufio"
	"bytes"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"

	. "github.com/pklnx/archivum/internal/jreport/jreporttest"
)

// fullReader returns bufio.ErrBufferFull again and again, as the
// quoted-printable decoder does after a long line, and ends after 100 calls.
type fullReader struct{ calls int }

func (r *fullReader) Read([]byte) (int, error) {
	if r.calls++; r.calls > 100 {
		return 0, io.EOF
	}
	return 0, bufio.ErrBufferFull
}

// TestReadHeaderStopsAtError: an ErrBufferFull of the reader itself is an
// error, not a long line. Counter-proof: drop the condition on the chunk's
// length.
func TestReadHeaderStopsAtError(t *testing.T) {
	r := &fullReader{}
	if _, err := readHeader(bufio.NewReader(r)); err == nil || r.calls > 1 {
		t.Errorf("error %v after %d reads", err, r.calls)
	}
}

// TestUnwrapHeaderLimits: a report whose header has too many fields, or a
// media type that is costly to parse, is not recognized and comes out as
// received, without taking many times its size. The same report within the
// limits is recognized. Counter-proofs: drop the count of fields, or parse
// with the standard library's ParseMediaType. TotalAlloc counts the whole
// process, so no test of this package may call t.Parallel.
func TestUnwrapHeaderLimits(t *testing.T) {
	report := string(Build(Fields, Original, "", true))
	params := func(n int) string {
		var b strings.Builder
		for i := 0; b.Len() < n; i++ {
			b.WriteString(";" + strconv.FormatInt(int64(i), 36) + "*0=b")
		}
		return b.String()
	}
	const (
		mixed    = "Content-Type: multipart/mixed"
		attached = "Content-Type: message/rfc822"
	)
	for name, c := range map[string]struct {
		msg        string
		recognized bool
		reason     string
	}{
		"9,900 fields":              {strings.Repeat("a:\r\n", 9900) + report, true, ""},
		"200,000 fields":            {strings.Repeat("a:\r\n", 200000) + report, false, "header of more than 10,000 fields"},
		"Content-Type of 60 KiB":    {strings.Replace(report, mixed, mixed+params(60<<10), 1), true, ""},
		"Content-Type of 1,000 KiB": {strings.Replace(report, mixed, mixed+params(1000<<10), 1), false, "not multipart/mixed"},
		"attached, 1,000 KiB":       {strings.Replace(report, attached, attached+params(1000<<10), 1), false, "the second part is not message/rfc822"},
	} {
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		rep, r, err := Unwrap(strings.NewReader(c.msg))
		runtime.ReadMemStats(&b)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if n := (b.TotalAlloc - a.TotalAlloc) >> 20; n >= 32 {
			t.Errorf("%s: %d MiB", name, n)
		}
		out, err := io.ReadAll(r)
		want := c.msg
		if c.recognized {
			want = Original
		}
		if err != nil || rep.Recognized != c.recognized || rep.Reason != c.reason || !bytes.Equal(out, []byte(want)) {
			t.Errorf("%s: recognized %v (%s), %d bytes, want %d, %v", name, rep.Recognized, rep.Reason, len(out), len(want), err)
		}
	}
}
