package attachtext

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// Office files (#127): OOXML (DOCX, XLSX, PPTX and their template and
// macro-enabled variants) and ODF (ODT, ODS, ODP and their templates).
// Both are ZIP packages of XML parts. They are read in the Go heap with
// archive/zip and encoding/xml, without the PDF slot: the reader shares no
// state between documents. Only the parts that hold visible text are
// opened, chosen by their declared type, and every byte is counted after
// unpacking and decoding (the limits in attachtext.go).

// officeTypes are the content types that declare an Office file. A part of
// another non-text type is looked at when its file name has an Office
// extension (officeExts). Either way only the content decides the format.
var officeTypes = map[string]bool{
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template":   true,
	"application/vnd.ms-word.document.macroenabled.12":                          true,
	"application/vnd.ms-word.template.macroenabled.12":                          true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.template":      true,
	"application/vnd.ms-excel.sheet.macroenabled.12":                            true,
	"application/vnd.ms-excel.template.macroenabled.12":                         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.openxmlformats-officedocument.presentationml.template":     true,
	"application/vnd.openxmlformats-officedocument.presentationml.slideshow":    true,
	"application/vnd.ms-powerpoint.presentation.macroenabled.12":                true,
	"application/vnd.ms-powerpoint.slideshow.macroenabled.12":                   true,
	"application/vnd.ms-powerpoint.template.macroenabled.12":                    true,
	"application/vnd.oasis.opendocument.text":                                   true,
	"application/vnd.oasis.opendocument.text-template":                          true,
	"application/vnd.oasis.opendocument.spreadsheet":                            true,
	"application/vnd.oasis.opendocument.spreadsheet-template":                   true,
	"application/vnd.oasis.opendocument.presentation":                           true,
	"application/vnd.oasis.opendocument.presentation-template":                  true,
}

// officeExts are the file name extensions under which an Office file is
// looked for in a part of a non-text type.
var officeExts = []string{
	".docx", ".docm", ".dotx", ".dotm",
	".xlsx", ".xlsm", ".xltx", ".xltm",
	".pptx", ".pptm", ".potx", ".potm", ".ppsx", ".ppsm",
	".odt", ".ott", ".ods", ".ots", ".odp", ".otp",
}

// hasOfficeExt reports whether name ends in an Office extension.
func hasOfficeExt(name string) bool {
	name = strings.ToLower(name)
	for _, ext := range officeExts {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	return false
}

var (
	zipSignature  = []byte("PK\x03\x04")
	zipDirRecord  = []byte("PK\x01\x02")
	cfbSignature  = []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}
	cfbEncrypted  = []byte("E\x00n\x00c\x00r\x00y\x00p\x00t\x00e\x00d\x00P\x00a\x00c\x00k\x00a\x00g\x00e\x00") // UTF-16LE
	maxEntryName  = 512                                                                                        // longer ZIP entry names are not indexed
	ctxCheckEvery = 1024
)

// looksOffice reports whether data starts like a ZIP or a CFB container,
// the only two things an Office file can be.
func looksOffice(data []byte) bool {
	return bytes.HasPrefix(data, zipSignature) || bytes.HasPrefix(data, cfbSignature)
}

// Errors that end the reading of a document. errOfficeLimit is what the
// capReader returns when a cap is reached; errDocLimit stops the whole
// document at a limit (the text so far is kept); errEncrypted and
// errNotOffice decide the status; any other error is damage.
var (
	errOfficeLimit = errors.New("office: limit reached")
	errDocLimit    = errors.New("office: document limit reached")
	errEncrypted   = errors.New("office: encrypted")
	errNotOffice   = errors.New("office: not an office file")
)

// officeHooks are test seams; nil hooks are skipped.
var officeHooks = struct {
	// read runs after the capReader handed bytes of a part to the XML
	// decoder; n is the count for that part so far (after the encoding
	// step).
	read func(part string, n int64)
	// zipOpen runs right before zip.NewReader.
	zipOpen func()
	// part runs when a part is about to be opened for reading.
	part func(name string)
	// token runs for every XML token with the size of its largest value
	// (character data, comment, directive, or the attribute values).
	token func(n int)
	// withTimeout makes the document's context.
	withTimeout func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}{withTimeout: context.WithTimeout}

// officeText is the outcome of one Office document. An empty status means
// it is not an Office file after all (found by extension only).
type officeText struct {
	text   string
	status Status
}

// Office extracts the text of one Office file, at most MaxText bytes,
// within the Office limits; data larger than MaxOfficeSize is
// StatusTooLarge. contentType is the attachment's (lower-cased) content
// type: when it declares an Office file, data that is none is
// StatusFailed, otherwise it has no Status. The error is ctx's when ctx was
// cancelled.
func (e *Extractor) Office(ctx context.Context, data []byte, contentType string) (Result, error) {
	declared := officeTypes[contentType]
	if len(data) > MaxOfficeSize {
		return Result{Status: StatusTooLarge, Office: true}, nil
	}
	t, err := e.office(ctx, data, declared, MaxText, officeTimeout)
	if err != nil || t.status == "" {
		return Result{}, err
	}
	return Result{Status: t.status, Text: t.text, Office: true}, nil
}

// office reads one Office file within min(officeTimeout, budget). It
// returns an error only when ctx was cancelled (not when a deadline passed:
// that is StatusTimeout). A panic in the reader is StatusFailed.
func (e *Extractor) office(ctx context.Context, data []byte, declared bool, maxText int, budget time.Duration) (t officeText, err error) {
	logger := slog.New(slog.DiscardHandler)
	if e != nil && e.pdf != nil && e.pdf.logger != nil {
		logger = e.pdf.logger
	}
	defer func() {
		if r := recover(); r != nil {
			// No file name and no text: only what kind of panic it was.
			what := fmt.Sprintf("%T", r)
			if re, ok := r.(runtime.Error); ok {
				what = re.Error()
			}
			logger.Warn("office: the reader panicked; the attachment counts as failed", "panic", what)
			t, err = officeText{status: StatusFailed}, nil
		}
	}()
	octx, cancel := officeHooks.withTimeout(ctx, min(officeTimeout, budget))
	defer cancel()
	return extractOffice(octx, data, declared, maxText)
}

// extractOffice decides the format by the content and reads the text.
func extractOffice(ctx context.Context, data []byte, declared bool, maxText int) (officeText, error) {
	notOne := officeText{}
	if declared {
		notOne.status = StatusFailed
	}
	switch {
	case bytes.HasPrefix(data, zipSignature):
	case bytes.HasPrefix(data, cfbSignature) && bytes.Contains(data, cfbEncrypted):
		// A password- or IRM-protected OOXML file: a CFB container that
		// holds the encrypted package.
		return officeText{status: StatusEncrypted}, nil
	default:
		return notOne, nil // DOC, XLS, PPT or something else
	}
	o := &officeDoc{ctx: ctx, sink: newTextSink(maxText)}
	err := o.read(data)
	switch {
	case err == nil, errors.Is(err, errDocLimit):
		if errors.Is(err, errDocLimit) {
			o.limited = true
		}
		return o.result(), nil
	case errors.Is(err, errNotOffice):
		return notOne, nil
	case errors.Is(err, errEncrypted):
		return officeText{status: StatusEncrypted}, nil
	case errors.Is(err, context.DeadlineExceeded):
		return officeText{status: StatusTimeout}, nil
	case errors.Is(err, context.Canceled):
		return officeText{}, err
	case errors.Is(err, errTooManyEntries):
		return officeText{status: StatusTooLarge}, nil
	}
	return officeText{status: StatusFailed}, nil
}

var errTooManyEntries = errors.New("office: too many ZIP entries")

// officeDoc is the state of one Office document being read.
type officeDoc struct {
	ctx   context.Context
	index map[string]*zip.File // by lower-cased name
	sink  *textSink
	// total is the count of bytes handed to the XML decoder over all
	// parts; tokens and parts are the XML tokens and parts read.
	total  int64
	tokens int
	parts  int
	// limited is set when a limit stopped a part or the document.
	limited bool
}

// read opens the ZIP package, finds its marker and reads the text.
func (o *officeDoc) read(data []byte) error {
	// Every central directory record that archive/zip accepts starts with
	// this signature, so the count bounds what zip.NewReader allocates.
	if bytes.Count(data, zipDirRecord) > maxOfficeEntries {
		return errTooManyEntries
	}
	if officeHooks.zipOpen != nil {
		officeHooks.zipOpen()
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return fmt.Errorf("office: zip: %w", err)
	}
	// Names are never used as paths, so an insecure one does not matter.
	o.index = make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		if len(f.Name) > maxEntryName {
			continue
		}
		name := strings.ToLower(f.Name)
		if _, dup := o.index[name]; dup {
			return errors.New("office: duplicate entry name")
		}
		o.index[name] = f
	}
	odf, err := o.odfMarker()
	if err != nil {
		return err
	}
	_, ooxml := o.index["[content_types].xml"]
	switch {
	case odf != "" && ooxml:
		return errors.New("office: both an ODF and an OOXML marker")
	case odf != "":
		return o.readODF(odf)
	case ooxml:
		return o.readOOXML()
	}
	return errNotOffice
}

// result turns the state at the end into a status and text.
func (o *officeDoc) result() officeText {
	text, over := o.sink.finish()
	limited := o.limited || over
	switch {
	case limited && text == "":
		return officeText{status: StatusTooLarge}
	case limited:
		return officeText{status: StatusTruncated, text: text}
	case text == "":
		return officeText{status: StatusNoText}
	}
	return officeText{status: StatusOK, text: text}
}

// open returns the unpacked stream of a ZIP entry and the counter of its
// packed bytes. Declared sizes decide nothing: the stream ends where the
// data ends, and the caps are counted on what comes out.
func (o *officeDoc) open(f *zip.File) (io.Reader, *countReader, error) {
	if f.Flags&1 != 0 {
		return nil, nil, errors.New("office: encrypted ZIP entry")
	}
	raw, err := f.OpenRaw()
	if err != nil {
		return nil, nil, fmt.Errorf("office: open entry: %w", err)
	}
	cr := &countReader{r: raw}
	switch f.Method {
	case zip.Store:
		return cr, cr, nil
	case zip.Deflate:
		return flate.NewReader(cr), cr, nil
	}
	return nil, nil, errors.New("office: unsupported compression method")
}

// part opens one XML part for the decoder: unpacked, decoded from UTF-16
// when it has a BOM (a UTF-8 BOM is stripped, anything else passes
// unchanged), then counted by a capReader.
func (o *officeDoc) part(name string, f *zip.File) (*capReader, error) {
	if officeHooks.part != nil {
		officeHooks.part(name)
	}
	o.parts++
	if o.parts > maxOfficeParts {
		return nil, errDocLimit
	}
	r, packed, err := o.open(f)
	if err != nil {
		return nil, err
	}
	decoded := transform.NewReader(r, unicode.BOMOverride(transform.Nop))
	return &capReader{r: decoded, ctx: o.ctx, part: name, total: &o.total, packed: packed, tag: newTagScan()}, nil
}

// countReader counts the bytes read through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// capReader hands the bytes of one part to the XML decoder and enforces the
// part cap (maxOfficePartBytes), the ratio cap (maxOfficeRatio) and the
// document's total cap (maxOfficeBytes) on what it hands out, after
// unpacking and decoding. It checks ctx on every Read.
//
// It never returns io.EOF at a cap: the decoder would turn an EOF inside a
// token into a syntax error. It returns at most the bytes left under the
// caps (a short read), so the cut is exact, and the same at the attribute
// cap of a start tag (maxXMLAttrs, see tagScan) and of a processing
// instruction (maxXMLProcInst), and errOfficeLimit on the next
// Read: so every byte below the cap reaches the decoder first, and damage in
// those bytes stays damage. When nothing is left under the caps it reads
// one more byte first: if the part ends there it returns io.EOF, so a part
// that fits the cap exactly is complete. The error it stops with (the
// sentinel or ctx's) is recorded in stop and returned again on every later
// Read, so no buffer in between can get past it, and the token loop
// classifies by it whatever the decoder reports instead (it reports a cut
// inside a multi-byte character as invalid UTF-8).
type capReader struct {
	r      io.Reader
	ctx    context.Context
	part   string
	n      int64        // bytes handed out for this part
	total  *int64       // bytes handed out for the document
	packed *countReader // packed bytes consumed, for the ratio
	stop   error        // the recorded error, nil until it stops
	whole  bool         // the total cap stopped it: stop the document
	extra  [1]byte      // the byte read to look past the caps
	peeked bool         // extra holds a byte not yet handed out
	tag    tagScan      // counts the attributes of the start tag read
}

// tagScan follows the markup the capReader hands out, ahead of the
// decoder, to cut a part before the decoder holds more than maxAttrs
// attributes of one start tag or more than maxPI bytes of one processing
// instruction. The decoder holds all attributes of a start tag at once
// (an attribute is an "=" outside quotes), so their number bounds its
// memory, not the part cap. It formats the version and encoding of an XML
// declaration with %q into its error, four bytes for every invalid one, so
// a declaration as long as the part would cost many times the part cap.
//
// Invariant: whatever the scanner believes, it may only cut earlier than
// the decoder would need, never later; every real start tag begins at a
// "<" where the scanner restarts with no quote open and counts its
// attributes. Two rules carry it:
//
//   - Every "<", in any state, restarts the tag scan (state 1). The decoder
//     (Strict) refuses a "<" inside a start tag, quoted values included,
//     so from a real start tag's "<" to its ">" the scanner sees the same
//     quotes and the same "=" outside them as the decoder and counts
//     exactly its attributes. Comments, CDATA sections, declarations, end
//     tags and processing instructions are followed only far enough not
//     to count their bytes as attributes; a ">", quote or "<?" inside them
//     can leave the scanner in a false state, but a false state only ever
//     counts more, and the next "<" ends it.
//   - The processing-instruction budget runs apart from the states. It
//     starts at a "<?" unless it is running already (so it never starts
//     late), counts every byte in every state, and stops only at the first
//     "?>" after that "<?". The decoder ends a processing instruction at
//     the first "?>" after its target name, which holds neither "?" nor
//     ">", so the budget covers each real one from its "<?" to its "?>",
//     or more. A "?>" inside a start tag (in a quoted value) stops only
//     the budget; the tag goes on being counted.
//
// A false "<?" (after a ">" inside a comment or CDATA section) starts the
// budget too: with no "?>" in the next maxPI bytes the part is cut there,
// and the document ends as truncated. That errs on the safe side and
// needs an odd file.
//
// TestTagScanDifferential and FuzzTagScan check the invariant against
// encoding/xml itself.
type tagScan struct {
	maxAttrs int  // attributes allowed in one start tag ("=" in one processing instruction)
	maxPI    int  // bytes allowed in one processing instruction, "<?" and "?>" included
	state    byte // 0 text, 1 after "<", 2 in a start tag, 3 in other markup, 4 in a processing instruction
	quote    byte // the quote an attribute value in a start tag opened, or 0
	attrs    int  // attributes of the start tag (or "=" of the processing instruction) so far
	piOn     bool // the processing-instruction budget runs
	pi       int  // bytes counted by the budget, its "<?" included
	prev     byte // the byte before, while the budget runs
}

// newTagScan returns a scanner with the production caps.
func newTagScan() tagScan { return tagScan{maxAttrs: maxXMLAttrs, maxPI: maxXMLProcInst} }

// scan follows p and returns the index of the byte that would take a start
// tag past maxAttrs or a processing instruction past maxPI, or -1.
func (t *tagScan) scan(p []byte) int {
	for i, b := range p {
		if t.piOn {
			t.pi++
			if t.pi > t.maxPI {
				return i
			}
			end := t.prev == '?' && b == '>'
			t.prev = b
			if end {
				t.piOn = false
				if t.state == 4 {
					t.state = 0
					continue
				}
			}
		}
		if b == '<' {
			t.state = 1
			continue
		}
		switch t.state {
		case 1:
			switch b {
			case '?':
				t.state, t.attrs = 4, 0
				if !t.piOn {
					t.piOn, t.pi = true, 2
				}
				t.prev = 0 // "<?>" ends nothing; the decoder needs a target name first
			case '!', '/':
				t.state = 3
			default:
				t.state, t.quote, t.attrs = 2, 0, 0
			}
		case 2:
			switch {
			case t.quote != 0:
				if b == t.quote {
					t.quote = 0
				}
			case b == '"' || b == '\'':
				t.quote = b
			case b == '>':
				t.state = 0
			case b == '=':
				t.attrs++
				if t.attrs > t.maxAttrs {
					return i
				}
			}
		case 3:
			if b == '>' {
				t.state = 0
			}
		case 4:
			if b == '=' {
				t.attrs++
				if t.attrs > t.maxAttrs {
					return i
				}
			}
		}
	}
	return -1
}

// left returns how many bytes the caps still allow, and whether the total
// cap is the one that binds.
func (c *capReader) left() (int64, bool) {
	ratio := max(officeRatioFree, maxOfficeRatio*c.packed.n)
	part := min(maxOfficePartBytes, ratio) - c.n
	total := maxOfficeBytes - *c.total
	if total <= part {
		return total, true
	}
	return part, false
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.stop != nil {
		return 0, c.stop
	}
	if err := c.ctx.Err(); err != nil {
		c.stop = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	left, whole := c.left()
	if left <= 0 && !c.peeked {
		if _, err := io.ReadFull(c.r, c.extra[:]); err != nil {
			return 0, err // io.EOF: the part ends exactly at the cap
		}
		c.peeked = true
		left, whole = c.left() // reading on may have raised the ratio cap
	}
	if left <= 0 {
		c.stop, c.whole = errOfficeLimit, whole
		return 0, c.stop
	}
	var n int
	var err error
	if c.peeked {
		p[0], n, c.peeked = c.extra[0], 1, false
	} else {
		if int64(len(p)) > left {
			p = p[:left]
		}
		n, err = c.r.Read(p)
	}
	if cut := c.tag.scan(p[:n]); cut >= 0 {
		// The bytes before the attribute go out; the sentinel comes
		// on the next Read, as at the other caps.
		n, err, c.stop = cut, nil, errOfficeLimit
	}
	c.n += int64(n)
	*c.total += int64(n)
	if officeHooks.read != nil {
		officeHooks.read(c.part, c.n)
	}
	return n, err
}
