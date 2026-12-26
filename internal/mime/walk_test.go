package mime

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/emersion/go-message"
)

const (
	topB0 = "Subject: s\r\nContent-Type: multipart/mixed; boundary=b0\r\n\r\n"
	// tail is a text and a PDF, the last parts of a container b0.
	tail = "--b0\r\nContent-Type: text/plain\r\n\r\nthe text\r\n" +
		"--b0\r\nContent-Type: application/pdf; name=a.pdf\r\n\r\nx\r\n--b0--\r\n"
)

// readers are the functions that walk a message.
var readers = map[string]func(raw string){
	"Parse":    func(raw string) { Parse(strings.NewReader(raw)) },
	"Index":    func(raw string) { Index(strings.NewReader(raw)) },
	"OpenPart": func(raw string) { _, _, _ = OpenPart(strings.NewReader(raw), 5, 1<<20) },
	"InlineParts": func(raw string) {
		_, _ = InlineParts(strings.NewReader(raw), func(Part) bool { return true }, 1<<20)
	},
	"Attachments": func(raw string) {
		_ = Attachments(strings.NewReader(raw), all, func(Attachment) bool { return true })
	},
}

// allocated returns the MiB fn allocates. It counts the whole process, so
// no test of this package may call t.Parallel.
func allocated(fn func()) uint64 {
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	fn()
	runtime.ReadMemStats(&b)
	return (b.TotalAlloc - a.TotalAlloc) >> 20
}

// upTo joins line(0), line(1), ... to at least n bytes.
func upTo(n int, line func(i int) string) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		b.WriteString(line(i))
	}
	return b.String()
}

// found lists the parts of a message as each function sees them, and fails
// when they disagree: every part of Parse opens with OpenPart, and the last
// one, a.pdf, is found by all.
func found(t *testing.T, name, raw string) *Message {
	t.Helper()
	m := Parse(strings.NewReader(raw))
	last := len(m.Parts) - 1
	if last < 0 || m.Parts[last].Filename != "a.pdf" {
		t.Errorf("%s: %d parts, the last is not a.pdf", name, len(m.Parts))
		return m
	}
	if names := Index(strings.NewReader(raw)).AttachmentNames; len(names) == 0 || names[len(names)-1] != "a.pdf" {
		t.Errorf("%s: Index: names %q", name, names)
	}
	if p, data, err := OpenPart(strings.NewReader(raw), last, 100); err != nil || p.Filename != "a.pdf" || string(data) != "x" {
		t.Errorf("%s: OpenPart: %+v %q %v", name, p, data, err)
	}
	in, err := InlineParts(strings.NewReader(raw), func(p Part) bool { return p.Filename == "a.pdf" }, 100)
	if err != nil || string(in[last]) != "x" {
		t.Errorf("%s: InlineParts: %d parts, %v", name, len(in), err)
	}
	var data string
	err = Attachments(strings.NewReader(raw), func(p Part) int64 {
		if p.Filename == "a.pdf" {
			return 100
		}
		return 0
	}, func(a Attachment) bool { data += fmt.Sprintf("%d %s", a.Index, a.Data); return true })
	if err != nil || !strings.HasSuffix(data, fmt.Sprintf("%d x", last)) {
		t.Errorf("%s: Attachments: %q %v", name, data, err)
	}
	return m
}

// TestHeaderMemory: a header made to cost many times its size is given up
// at a limit before the memory is taken, whichever function reads it.
// Counter-proofs: a limit of 1<<30 for maxPartHeaderFields, MaxHeaderFields
// or maxMediaType fails its shapes.
func TestHeaderMemory(t *testing.T) {
	for shape, h := range map[string]string{
		"a:":        upTo(1<<20-1000, func(int) string { return "a:\n" }),
		"names":     upTo(1<<20-1000, func(i int) string { return strconv.FormatInt(int64(i), 36) + ":\n" }),
		"parameter": "Content-Type: application/x" + upTo(1<<20-1000, func(i int) string { return ";" + strconv.FormatInt(int64(i), 36) + "*0=b" }) + "\r\n",
	} {
		for place, raw := range map[string]string{
			"part":    topB0 + "--b0\r\n" + h + "\r\nx\r\n--b0--\r\n",
			"message": "Subject: s\r\n" + h + "\r\nx\r\n",
		} {
			for name, read := range readers {
				if n := allocated(func() { read(raw) }); n >= 16 {
					t.Errorf("%s, %s in the header of the %s: %d MiB", name, shape, place, n)
				}
			}
		}
	}
}

// TestHeaderLimits: at each limit a message just within it is complete,
// and one at least 8 KiB of short lines beyond it is truncated, keeping
// the parts before the limit and the subject. Counter-proofs: each limit
// raised to 1<<30, one at a time, fails its row.
func TestHeaderLimits(t *testing.T) {
	const first = "--b0\r\nContent-Type: text/plain\r\n\r\nfirst\r\n"
	fields := func(n int) string { return strings.Repeat("a:\r\n", n) }
	folded := func(n int) string {
		return "X-Fold: a" + strings.Repeat("\r\n "+strings.Repeat("b", 61), n/64) + "\r\n"
	}
	inPart := func(h string) string {
		return topB0 + first + "--b0\r\n" + h + "Content-Type: application/pdf; name=a.pdf\r\n\r\nx\r\n--b0--\r\n"
	}
	// long is a media type of n bytes that names a.pdf.
	long := func(kind string, n int) string {
		return kind + "; name=a.pdf; filename=a.pdf; p=" + strings.Repeat("v", n-len(kind)-len("; name=a.pdf; filename=a.pdf; p="))
	}
	five := func(n int) string {
		return topB0 + first + strings.Repeat("--b0\r\n"+folded(n)+"Content-Type: application/pdf; name=a.pdf\r\n\r\nx\r\n", 5) + "--b0--\r\n"
	}
	inTop := func(h string) string {
		return "Subject: s\r\n" + h + strings.TrimPrefix(topB0, "Subject: s\r\n") + first + tail
	}
	for name, c := range map[string]struct {
		within, beyond string
		parts          int // of beyond
	}{
		"fields of a part":           {inPart(fields(990)), inPart(fields(4000)), 1},
		"bytes of a part":            {inPart(folded(1<<20 - 8<<10)), inPart(folded(1<<20 + 16<<10)), 1},
		"bytes of all part headers":  {five(4<<20/5 - 8<<10), five(900 << 10), 5},
		"Content-Type of a part":     {inPart("Content-Type: " + long("application/pdf", 64<<10) + "\r\n"), inPart("Content-Type: " + long("application/pdf", 64<<10+1) + "\r\n"), 1},
		"Content-Disposition":        {inPart("Content-Disposition: " + long("attachment", 64<<10) + "\r\n"), inPart("Content-Disposition: " + long("attachment", 64<<10+1) + "\r\n"), 1},
		"fields of the message":      {inTop(fields(9900)), inTop(fields(14000)), 0},
		"bytes of the message":       {inTop(folded(1<<20 - 8<<10)), inTop(folded(1<<20 + 16<<10)), 0},
		"Disposition of the message": {inTop("Content-Disposition: " + long("inline", 64<<10) + "\r\n"), inTop("Content-Disposition: " + long("inline", 64<<10+1) + "\r\n"), 0},
	} {
		m := found(t, name, c.within)
		if m.Truncated || m.Subject != "s" || m.Text != "first" {
			t.Errorf("%s, within: truncated %v, subject %q, text %q", name, m.Truncated, m.Subject, m.Text)
		}
		m = Parse(strings.NewReader(c.beyond))
		if !m.Truncated || m.Subject != "s" || len(m.Parts) != c.parts || c.parts > 0 && m.Text != "first" {
			t.Errorf("%s, beyond: truncated %v, subject %q, %d parts, text %q", name, m.Truncated, m.Subject, len(m.Parts), m.Text)
		}
		if _, _, err := OpenPart(strings.NewReader(c.beyond), c.parts, 100); !errors.Is(err, ErrNoPart) {
			t.Errorf("%s, beyond: OpenPart: %v", name, err)
		}
		if err := Attachments(strings.NewReader(c.beyond), all, func(Attachment) bool { return true }); err != nil {
			t.Errorf("%s, beyond: Attachments: %v", name, err)
		}
	}
}

// chunks hands out b in pieces of n bytes.
type chunks struct {
	b string
	n int
}

func (c *chunks) Read(p []byte) (int, error) {
	if c.b == "" {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), c.n)], c.b)
	c.b = c.b[n:]
	return n, nil
}

// TestHeaderLimitChunks: the chunk that ends a header may hold the start of
// the next one and must not be cut, whatever its size. Counter-proof: let
// the meter return only the bytes up to the limit, as with last set.
func TestHeaderLimitChunks(t *testing.T) {
	var b strings.Builder
	b.WriteString(topB0)
	for i := range MaxDepth - 1 {
		fmt.Fprintf(&b, "--b%d\r\n%sContent-Type: multipart/mixed; boundary=b%d\r\n\r\n", i, strings.Repeat("a:\r\n", 990), i+1)
	}
	fmt.Fprintf(&b, "--b%d\r\n%s\r\ninnermost\r\n--b%d--\r\n", MaxDepth-1, strings.Repeat("a:\r\n", 990), MaxDepth-1)
	for _, n := range []int{1, 7, 4096} {
		if m := Parse(&chunks{b.String(), n}); m.Truncated || m.Text != "innermost" {
			t.Errorf("chunks of %d: truncated %v, text %q", n, m.Truncated, m.Text)
		}
	}
}

// TestBodyIsNotHeader: a long rest of a part or text after a nested
// container is not counted as the next part's header. Counter-proofs: walk
// without drain, or drain the decoded body.
func TestBodyIsNotHeader(t *testing.T) {
	lines := strings.Repeat("$$$ not base64 $$$\r\n", 5000)
	for name, raw := range map[string]string{
		"corrupt base64": topB0 + "--b0\r\nContent-Type: application/x\r\nContent-Transfer-Encoding: base64\r\n\r\n" + lines + tail,
		"unwanted part":  topB0 + "--b0\r\nContent-Type: application/x\r\n\r\n" + lines + tail,
		"after a nested container": topB0 + "--b0\r\nContent-Type: multipart/mixed; boundary=in\r\n\r\n--in\r\nContent-Type: application/x\r\n\r\ny\r\n--in--\r\n" +
			lines + tail,
	} {
		if m := found(t, name, raw); m.Truncated || len(m.Parts) != 3 || m.Text != "the text" {
			t.Errorf("%s: truncated %v, %d parts, text %q", name, m.Truncated, len(m.Parts), m.Text)
		}
	}
}

// TestPreambleIsNotHeader: the text before a container's first boundary is
// not counted as a header, also when its lines begin like the boundary.
// Counter-proofs: hand the container to its reader without skipPreamble
// (all fail), or stop at any line that starts with the boundary ("like a
// boundary" fails).
func TestPreambleIsNotHeader(t *testing.T) {
	const outer = "Subject: s\r\nContent-Type: multipart/mixed; boundary=o\r\n\r\n--o\r\nContent-Type: text/plain\r\n\r\nfirst\r\n--o\r\n"
	lines := strings.Repeat(strings.Repeat("x", 28)+"\r\n", 5000)
	for name, c := range map[string]struct {
		raw, text string
		parts     int
	}{
		"5,000 lines":     {topB0 + lines + tail, "the text", 2},
		"1.2 MiB":         {topB0 + upTo(1200<<10, func(int) string { return strings.Repeat("x", 70) + "\r\n" }) + tail, "the text", 2},
		"like a header":   {topB0 + strings.Repeat("a:\r\n", 5000) + tail, "the text", 2},
		"like a boundary": {topB0 + strings.Repeat("--b0x\r\n--b0 --\r\n", 5000) + tail, "the text", 2},
		"inner container": {outer + "Content-Type: multipart/mixed; boundary=b0\r\n\r\n" + lines + tail + "\r\n--o\r\nContent-Type: application/pdf; name=a.pdf\r\n\r\nx\r\n--o--\r\n", "first", 4},
	} {
		if m := found(t, name, c.raw); m.Truncated || m.Text != c.text || len(m.Parts) != c.parts {
			t.Errorf("%s: truncated %v, %d parts, text %q", name, m.Truncated, len(m.Parts), m.Text)
		}
	}
	// The first header after a long preamble is bounded all the same.
	hostile := topB0 + lines + "--b0\r\n" + strings.Repeat("a:\n", 1<<19) + "\r\nx\r\n--b0--\r\n"
	var m *Message
	if n := allocated(func() { m = Parse(strings.NewReader(hostile)) }); !m.Truncated || n >= 16 {
		t.Errorf("large header after a preamble: truncated %v, %d MiB", m.Truncated, n)
	}
}

// TestContainerLimit: multipart containers are bounded too, and counted
// apart from the leaf parts. Counter-proof: walk without the condition on
// containers.
func TestContainerLimit(t *testing.T) {
	empty := func(n int) string {
		return topB0 + strings.Repeat("--b0\r\nContent-Type: multipart/x; boundary=c\r\n\r\n--c--\r\n", n) + tail
	}
	// The message itself is a container.
	if m := found(t, "within", empty(MaxParts-1)); m.Truncated || len(m.Parts) != 2 {
		t.Errorf("%d containers: truncated %v, %d parts", MaxParts, m.Truncated, len(m.Parts))
	}
	if m := Parse(strings.NewReader(empty(MaxParts))); !m.Truncated || len(m.Parts) != 0 || m.Subject != "s" {
		t.Errorf("%d containers: truncated %v, %d parts", MaxParts+1, m.Truncated, len(m.Parts))
	}
	if m := Parse(strings.NewReader(manyParts(MaxParts - 1))); len(m.Parts) != MaxParts {
		t.Errorf("%d leaf parts: %d listed", MaxParts, len(m.Parts))
	}
}

// leaf is what a walk hands out for a part.
type leaf struct {
	header, body string
	failed       bool // the body could not be read to its end
}

func readLeaf(e *message.Entity) leaf {
	var h strings.Builder
	for f := e.Header.Fields(); f.Next(); {
		raw, _ := f.Raw()
		h.Write(raw)
	}
	body, err := io.ReadAll(e.Body)
	return leaf{h.String(), string(body), err != nil}
}

// TestWalkAsLibrary holds the walk, and skipPreamble's rule for the first
// boundary, to go-message's own walk: the same parts and bytes for random
// messages within the limits. Counter-proofs: do not drain the text after a
// container, or leave out skipPreamble.
func TestWalkAsLibrary(t *testing.T) {
	several := 0
	for seed := range 2000 {
		raw := randomMessage(rand.New(rand.NewPCG(uint64(seed), 1)))
		size := []int{1 << 20, 7, 4096, 100}[seed%4]
		var want, got []leaf
		ent, wantErr := message.Read(&chunks{raw, size})
		if ent != nil {
			wantErr = ent.Walk(func(_ []int, e *message.Entity, _ error) error {
				if e.MultipartReader() == nil {
					want = append(want, readLeaf(e))
				}
				return nil
			})
		}
		w, gotErr := open(&chunks{raw, size})
		if gotErr == nil {
			gotErr = w.walk(func(e *message.Entity, index int) error {
				if index != len(got) {
					t.Errorf("seed %d: part %d has index %d", seed, len(got), index)
				}
				got = append(got, readLeaf(e))
				return nil
			})
		}
		if !slices.Equal(got, want) || (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("seed %d: %d parts (%v), the library has %d (%v)", seed, len(got), gotErr, len(want), wantErr)
		}
		if len(want) > 1 {
			several++
		}
	}
	if several < 500 {
		t.Errorf("only %d messages with several parts", several)
	}
}

// randomMessage builds a message with random nesting, broken boundaries and
// encodings, and text before and after the parts.
func randomMessage(r *rand.Rand) string {
	var b strings.Builder
	nl := "\r\n"
	if r.IntN(5) == 0 {
		nl = "\n"
	}
	pick := func(s ...string) string { return s[r.IntN(len(s))] }
	text := func(lines int, boundary string) {
		for range lines {
			b.WriteString(pick("hello", "", "QUJDREVG", "=C3=A4 x", "\xe4\xf6", "$$$", " folded", "a: b",
				"--"+boundary+"x", "--"+boundary+" x", "--"+boundary+" --", "--x", "--") + nl)
		}
		if r.IntN(20) == 0 {
			b.WriteString(strings.Repeat("long ", 1500) + nl) // longer than the library's buffer
		}
	}
	boundaries := 0
	var entity func(depth int)
	entity = func(depth int) {
		for range r.IntN(3) {
			b.WriteString(pick("X-A: b"+nl, "X-Long: "+strings.Repeat("v", 5000)+nl, ": empty"+nl, "x : blank"+nl, "Fold: a"+nl+"\tb"+nl))
		}
		if r.IntN(6) == 0 {
			b.WriteString(strings.Repeat("a:"+nl, r.IntN(900)))
		}
		if depth < 5 && (depth == 0 && r.IntN(5) > 0 || r.IntN(3) == 0) {
			bd := "b" + strconv.Itoa(boundaries)
			boundaries++
			if r.IntN(15) == 0 {
				bd = "b0"
			}
			b.WriteString("Content-Type: multipart/" + pick("mixed", "digest") + pick("; boundary="+bd, ";"+nl+" boundary=\""+bd+"\"", "; boundary="+bd, "; boundary="+bd, "") + nl + nl)
			if r.IntN(3) == 0 {
				text(pickInt(r, 5, 50, 6000), bd) // before the first boundary
			}
			for range r.IntN(5) {
				b.WriteString("--" + bd + pick("", "", " ", "\t ") + nl)
				entity(depth + 1)
				b.WriteString(nl)
			}
			if r.IntN(6) > 0 {
				b.WriteString("--" + bd + "--" + pick("", " ") + nl)
			}
			if r.IntN(3) == 0 {
				text(pickInt(r, 5, 50, 6000), "after") // after the last one
			}
			return
		}
		b.WriteString(pick("", "Content-Type: text/plain; charset=iso-8859-1"+nl, "Content-Type: text/plain; charset=none"+nl, "Content-Type: ;;"+nl, "Content-Type: message/rfc822"+nl))
		b.WriteString(pick("", "Content-Transfer-Encoding: base64"+nl, "Content-Transfer-Encoding: quoted-printable"+nl, "Content-Transfer-Encoding: what"+nl) + nl)
		text(r.IntN(6), "y")
	}
	entity(0)
	return b.String()
}

// pickInt returns a random number below one of the limits.
func pickInt(r *rand.Rand, limits ...int) int { return r.IntN(limits[r.IntN(len(limits))]) }

// TestLimitHeader: the reader ends at the end of a line, so that a parser
// of a header keeps every field before the limit.
func TestLimitHeader(t *testing.T) {
	for name, raw := range map[string]string{
		"fields": strings.Repeat("a:b\r\n", MaxHeaderFields*2),
		"bytes":  strings.Repeat(strings.Repeat("k", 300)+":b\r\n", 5000),
	} {
		for _, n := range []int{7, 4096, 1 << 20} {
			got, err := io.ReadAll(LimitHeader(&chunks{raw, n}))
			if err != nil || !strings.HasPrefix(raw, string(got)) || !bytes.HasSuffix(got, []byte("b\r\n")) {
				t.Errorf("%s, chunks of %d: %d bytes, %v", name, n, len(got), err)
			}
			if len(got) > MaxHeaderBytes+8<<10 || bytes.Count(got, []byte("\n")) > MaxHeaderFields+3+1 {
				t.Errorf("%s, chunks of %d: %d bytes, %d lines", name, n, len(got), bytes.Count(got, []byte("\n")))
			}
		}
	}
	// A line longer than the limit is cut soon after it: no line end comes.
	// Counter-proof: drop m.bytes < -4<<10 from headerMeter.Read.
	line := "Subject: " + strings.Repeat("k", 3<<19)
	for _, n := range []int{7, 4096, 1 << 20} {
		got, err := io.ReadAll(LimitHeader(&chunks{line, n}))
		if err != nil || !strings.HasPrefix(line, string(got)) || len(got) < MaxHeaderBytes || len(got) > MaxHeaderBytes+8<<10 {
			t.Errorf("one line, chunks of %d: %d bytes, %v", n, len(got), err)
		}
	}
	short := "Subject: s\r\n\r\nbody"
	if got, err := io.ReadAll(LimitHeader(strings.NewReader(short))); err != nil || string(got) != short {
		t.Errorf("short message: %q %v", got, err)
	}
}
