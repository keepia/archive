package mime

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"mime"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

const (
	// MaxHeaderBytes bounds a message's own header.
	MaxHeaderBytes = 1 << 20
	// MaxHeaderFields bounds the fields of a message's own header: each
	// takes some 350 bytes of memory, even an empty one.
	MaxHeaderFields = 10000
	// The same for the header of one part, and the bytes of all of them.
	maxPartHeaderBytes  = 1 << 20
	maxPartHeaderFields = 1000
	maxPartHeadersTotal = 4 << 20
	// maxMediaType bounds a Content-Type or Content-Disposition value:
	// parsing one takes up to 110 times its size.
	maxMediaType = 64 << 10
)

// headerMeter reads r and, while on, refuses to read on with err once a
// limit is passed. It reads at most 4 KiB at a time, so at most that is
// read beyond a limit, and a chunk that also holds what follows the header
// is always passed on whole. A field is a line that does not start with a
// space or a tab, so the count is never below the parser's.
type headerMeter struct {
	r             io.Reader
	err           error
	on, hit       bool
	last          bool // nothing is read after the limit: end at a line
	bytes, fields int  // left
	inLine        bool
}

func (m *headerMeter) start(bytes, fields int) {
	// Not fields: the line break before a boundary, the boundary, and the
	// blank line after the header.
	m.on, m.bytes, m.fields, m.inLine = true, bytes, fields+3, true
}

func (m *headerMeter) Read(p []byte) (int, error) {
	if !m.on {
		return m.r.Read(p)
	}
	// A reader of a header alone may go on for up to 4 KiB, to the end of
	// the line.
	if m.fields < 0 || m.bytes < 0 && !m.last || m.bytes < -4<<10 {
		m.hit = true
		return 0, m.err
	}
	n, err := m.r.Read(p[:min(len(p), 4<<10)])
	m.bytes -= n
	for i, c := range p[:n] {
		if !m.inLine && c != ' ' && c != '\t' {
			if m.fields--; m.fields < 0 && m.last {
				return i, nil
			}
		}
		m.inLine = c != '\n'
	}
	if i := bytes.LastIndexByte(p[:n], '\n'); m.last && m.bytes < 0 && i >= 0 {
		m.fields = -1 // the end
		return i + 1, nil
	}
	return n, err
}

// LimitHeader returns a reader of a message for a parser of its header
// alone: it ends (io.EOF) after MaxHeaderBytes or MaxHeaderFields, at the
// end of a line unless the line is longer than 4 KiB.
func LimitHeader(r io.Reader) io.Reader {
	m := &headerMeter{r: r, err: io.EOF, last: true}
	m.start(MaxHeaderBytes, MaxHeaderFields)
	return m
}

// ParseMediaType is mime.ParseMediaType for a value of a mail: one over
// maxMediaType is an error.
func ParseMediaType(v string) (string, map[string]string, error) {
	if len(v) > maxMediaType {
		return "", nil, errLimit
	}
	return mime.ParseMediaType(v)
}

// walker walks the parts of a message within the limits.
type walker struct {
	meter *headerMeter
	root  *message.Entity
	total int // bytes of part headers left
	cut   bool
}

// open reads the message's own header. When it is over a limit, root has
// the fields before it and walk returns errLimit at once.
func open(r io.Reader) (*walker, error) {
	w := &walker{meter: &headerMeter{r: r, err: errLimit}, total: maxPartHeadersTotal}
	w.meter.start(MaxHeaderBytes, MaxHeaderFields)
	br := bufio.NewReader(w.meter)
	h, err := textproto.ReadHeader(br)
	w.meter.on = false
	if err != nil && !w.meter.hit {
		return nil, err
	}
	if w.meter.hit || !mediaTypesFit(&h) {
		w.cut, w.root = true, &message.Entity{Header: message.Header{Header: h}}
		return w, nil
	}
	w.root, _ = message.New(message.Header{Header: h}, br) // the error is an unknown encoding or charset
	return w, nil
}

func mediaTypesFit(h *textproto.Header) bool {
	return len(h.Get("Content-Type")) <= maxMediaType && len(h.Get("Content-Disposition")) <= maxMediaType
}

// skipPreamble reads the text before a container's first boundary, which is
// no header, while the meter is off. It returns the rest of the container
// from the line that ends it: the boundary, or what no part can follow.
func skipPreamble(r io.Reader, boundary string) io.Reader {
	br := bufio.NewReader(r)
	dash := []byte("--" + boundary)
	for {
		line, err := br.ReadSlice('\n')
		if err != nil {
			return io.MultiReader(bytes.NewReader(bytes.Clone(line)), failed{err})
		}
		// The library's rules: a boundary line, or the closing one.
		rest, ok := bytes.CutPrefix(line, dash)
		if !ok {
			continue
		}
		end, closing := bytes.CutPrefix(rest, []byte("--"))
		rest, end = bytes.TrimLeft(rest, " \t"), bytes.TrimLeft(end, " \t")
		if string(rest) == "\r\n" || string(rest) == "\n" || closing && string(end) == "\r\n" {
			return io.MultiReader(bytes.NewReader(bytes.Clone(line)), br)
		}
	}
}

// failed is a reader that has only an error.
type failed struct{ err error }

func (f failed) Read([]byte) (int, error) { return 0, f.err }

// next reads the next part's header.
func (w *walker) next(mr *textproto.MultipartReader) (*textproto.Part, error) {
	w.meter.start(min(maxPartHeaderBytes, w.total), maxPartHeaderFields)
	p, err := mr.NextPart()
	w.meter.on = false
	if w.meter.hit {
		return nil, errLimit
	}
	if err != nil {
		return nil, err
	}
	for f := p.Header.Fields(); f.Next(); {
		raw, _ := f.Raw()
		w.total -= len(raw)
	}
	if w.total < 0 || !mediaTypesFit(&p.Header) {
		return nil, errLimit
	}
	return p, nil
}

// walk calls fn for each leaf part in order, with its index. It returns
// errLimit at a limit, the error of fn, or that of the multipart.
func (w *walker) walk(fn func(part *message.Entity, index int) error) error {
	if w.cut {
		return errLimit
	}
	type level struct {
		mr  *textproto.MultipartReader
		raw io.Reader // the container itself, nil for the message
	}
	var (
		levels             []level
		part               = w.root
		raw                io.Reader
		leaves, containers int
	)
	for {
		if leaves >= MaxParts {
			return errLimit
		}
		if part.MultipartReader() != nil {
			if containers >= MaxParts || len(levels) >= MaxDepth {
				return errLimit
			}
			containers++
			_, params, _ := part.Header.ContentType()
			body := skipPreamble(part.Body, params["boundary"])
			levels = append(levels, level{textproto.NewMultipartReader(body, params["boundary"]), raw})
		} else {
			if err := fn(part, leaves); err != nil {
				return err
			}
			leaves++
			drain(raw)
		}
		for part = nil; part == nil; {
			if len(levels) == 0 {
				return nil
			}
			l := levels[len(levels)-1]
			p, err := w.next(l.mr)
			if errors.Is(err, io.EOF) {
				levels = levels[:len(levels)-1]
				drain(l.raw)
				continue
			}
			if err != nil {
				return err
			}
			raw = p
			part, _ = message.New(message.Header{Header: p.Header}, p)
		}
	}
}

// drain reads the rest of a part undecoded, so that the meter sees only
// headers.
func drain(r io.Reader) {
	if r != nil {
		_, _ = io.Copy(io.Discard, r)
	}
}
