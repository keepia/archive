package attachtext

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// xmlHandler takes the tokens of one XML part. start returns skip to leave
// out the element's whole subtree. An error stops the document: errDocLimit
// keeps the text so far, anything else is damage.
type xmlHandler interface {
	start(e xml.StartElement) (skip bool, err error)
	end(e xml.EndElement) error
	text(b []byte) error
}

// partResetter is a handler that is shared by several parts and keeps
// state between tokens: readXML resets it before each part, so a part cut
// inside an element leaves nothing open for the next one.
type partResetter interface {
	resetPart()
}

// errXMLSyntax is the damage the decoder reports. Its own error is never
// formatted: it can quote a name as long as the part (an undefined entity,
// an invalid or mismatched element name), and only its class matters.
var errXMLSyntax = errors.New("office: XML not well-formed")

// readXML streams one part through handler, token by token, under the
// limits. It returns nil at the end of the part, also when a part cap, the
// ratio cap or maxXMLNamespaces stopped it (o.limited is set then); errDocLimit when a
// document limit stopped it; ctx's error at its deadline or when it was
// cancelled; any other error is damage.
func (o *officeDoc) readXML(name string, f *zip.File, h xmlHandler) error {
	cr, err := o.part(name, f)
	if err != nil {
		return err
	}
	if r, ok := h.(partResetter); ok {
		r.resetPart()
	}
	dec := xml.NewDecoder(cr)
	// Only the five predefined entities and numeric references are known;
	// encoding/xml reads no DTD and does no I/O.
	dec.Strict = true
	dec.Entity = nil
	dec.AutoClose = nil
	dec.CharsetReader = charsetReader
	var (
		depth     int
		skipAt    int // depth of the element whose subtree is skipped, 0 if none
		root      bool
		directive bool
		// nsHeld counts the namespace declarations of the open elements,
		// nsAt those of each open depth: the decoder keeps all of them
		// until their element ends.
		nsHeld int
		nsAt   [maxXMLDepth + 1]int
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			return o.classify(cr, err)
		}
		o.tokens++
		if o.tokens > maxXMLTokens {
			return errDocLimit
		}
		if o.tokens%ctxCheckEvery == 0 {
			if err := o.ctx.Err(); err != nil {
				return err
			}
		}
		if officeHooks.token != nil {
			officeHooks.token(tokenSize(tok))
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			root = true
			if depth > maxXMLDepth {
				return errors.New("office: XML nested too deeply")
			}
			nsAt[depth] = namespaceDecls(t)
			nsHeld += nsAt[depth]
			if nsHeld > maxXMLNamespaces {
				// A cap like the part cap: the text so far is kept and
				// the next part is read.
				o.limited = true
				return nil
			}
			if skipAt > 0 {
				continue
			}
			skip, err := h.start(t)
			if err != nil {
				return err
			}
			if skip {
				skipAt = depth
			}
		case xml.EndElement:
			switch skipAt {
			case depth:
				skipAt = 0
			case 0:
				if err := h.end(t); err != nil {
					return err
				}
			}
			nsHeld -= nsAt[depth]
			depth--
		case xml.CharData:
			if skipAt == 0 && depth > 0 {
				if err := h.text(t); err != nil {
					return err
				}
			}
		case xml.Directive:
			// Only one DOCTYPE before the root and without an internal
			// subset: it names at most an external DTD, which is never
			// read, and declares no entity.
			if directive || root || !isPlainDoctype(t) {
				return errors.New("office: XML directive refused")
			}
			directive = true
		}
	}
}

// classify turns the error that ended a part's tokens into readXML's
// result. The error the capReader recorded comes first, whatever the
// decoder returned: a cut inside a multi-byte character comes back as
// invalid UTF-8, and the node it broke is dropped (a node cut at a rune
// boundary has kept its partial text already).
func (o *officeDoc) classify(cr *capReader, err error) error {
	switch {
	case errors.Is(cr.stop, errOfficeLimit):
		o.limited = true
		if cr.whole {
			return errDocLimit
		}
		return nil
	case cr.stop != nil:
		return cr.stop // ctx's: a deadline or a cancel
	case errors.Is(err, io.EOF):
		return nil
	}
	return errXMLSyntax
}

// namespaceDecls counts the namespace declarations of a start tag
// (xmlns="…" and xmlns:p="…"), as the decoder hands them out.
func namespaceDecls(e xml.StartElement) int {
	n := 0
	for _, a := range e.Attr {
		if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
			n++
		}
	}
	return n
}

// isPlainDoctype reports whether a directive is a DOCTYPE without an
// internal subset. A '[' inside a quoted system id is refused too, which
// is fail-safe.
func isPlainDoctype(d xml.Directive) bool {
	rest, ok := bytes.CutPrefix(d, []byte("DOCTYPE"))
	if !ok || len(rest) == 0 || !isXMLSpace(rest[0]) {
		return false
	}
	return !bytes.ContainsRune(rest, '[')
}

func isXMLSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// charsetReader accepts only the encodings the transform before the
// decoder has already turned into UTF-8. It never copies the name, which
// can be as long as maxXMLProcInst allows: a long one is refused at once.
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	if len(charset) > len("utf-16le") {
		return nil, errUnsupportedEncoding
	}
	for _, known := range []string{"utf-8", "utf-16", "utf-16le", "utf-16be"} {
		if strings.EqualFold(charset, known) {
			return input, nil
		}
	}
	return nil, errUnsupportedEncoding
}

var errUnsupportedEncoding = errors.New("office: unsupported XML encoding")

// tokenSize is the size of a token's largest value, for officeHooks.token.
func tokenSize(tok xml.Token) int {
	switch t := tok.(type) {
	case xml.CharData:
		return len(t)
	case xml.Comment:
		return len(t)
	case xml.Directive:
		return len(t)
	case xml.ProcInst:
		return len(t.Inst)
	case xml.StartElement:
		n := 0
		for _, a := range t.Attr {
			n = max(n, len(a.Value))
		}
		return n
	}
	return 0
}

// textSink collects the text of one document in a builder capped at max
// bytes. It drops the leading whitespace of each line and keeps at most
// one line break in a row. When the text would pass max, it keeps what
// fits and returns errDocLimit, which stops the document.
type textSink struct {
	b   strings.Builder
	max int
}

func newTextSink(max int) *textSink { return &textSink{max: max} }

// atLineStart reports whether the next text starts a line.
func (s *textSink) atLineStart() bool {
	str := s.b.String()
	return str == "" || str[len(str)-1] == '\n'
}

// write adds text.
func (s *textSink) write(t string) error {
	if s.atLineStart() {
		t = strings.TrimLeftFunc(t, unicode.IsSpace)
	}
	if t == "" {
		return nil
	}
	if room := s.max - s.b.Len(); len(t) > room {
		s.b.WriteString(truncateText(t, room))
		return errDocLimit
	}
	s.b.WriteString(t)
	return nil
}

// writeBytes adds text given as bytes.
func (s *textSink) writeBytes(b []byte) error { return s.write(string(b)) }

// newline ends a line, unless the text is at the start of one.
func (s *textSink) newline() error {
	if s.atLineStart() {
		return nil
	}
	return s.write("\n")
}

// finish returns the text, normalised to NFKC like PDF text, and whether
// the normalisation made it longer than max (it is cut again then).
// Blank text comes back empty.
func (s *textSink) finish() (string, bool) {
	t := cleanText(norm.NFKC.String(s.b.String()))
	t = strings.TrimRightFunc(t, unicode.IsSpace)
	over := len(t) > s.max
	t = truncateText(t, s.max)
	if strings.TrimSpace(t) == "" {
		return "", over
	}
	if !utf8.ValidString(t) {
		t = strings.ToValidUTF8(t, "")
	}
	return t, over
}
