package attachtext

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"net/url"
	"sort"
	"strings"
)

// OOXML namespaces, Transitional and Strict.
const (
	nsContentTypes = "http://schemas.openxmlformats.org/package/2006/content-types"
	nsMC           = "http://schemas.openxmlformats.org/markup-compatibility/2006"
)

var (
	nsWord  = nsSet("http://schemas.openxmlformats.org/wordprocessingml/2006/main", "http://purl.oclc.org/ooxml/wordprocessingml/main")
	nsSheet = nsSet("http://schemas.openxmlformats.org/spreadsheetml/2006/main", "http://purl.oclc.org/ooxml/spreadsheetml/main")
	nsDraw  = nsSet("http://schemas.openxmlformats.org/drawingml/2006/main", "http://purl.oclc.org/ooxml/drawingml/main")
)

func nsSet(uris ...string) map[string]bool {
	m := map[string]bool{}
	for _, u := range uris {
		m[u] = true
	}
	return m
}

// ooxmlFamily is what an OOXML package is.
type ooxmlFamily int

const (
	familyWord ooxmlFamily = iota + 1
	familySheet
	familySlides
)

const (
	ctWML = "application/vnd.openxmlformats-officedocument.wordprocessingml."
	ctSML = "application/vnd.openxmlformats-officedocument.spreadsheetml."
	ctPML = "application/vnd.openxmlformats-officedocument.presentationml."
)

// ooxmlMain are the content types of a main part (lower-cased).
var ooxmlMain = map[string]ooxmlFamily{
	ctWML + "document.main+xml":                                        familyWord,
	ctWML + "template.main+xml":                                        familyWord,
	"application/vnd.ms-word.document.macroenabled.main+xml":           familyWord,
	"application/vnd.ms-word.template.macroenabledtemplate.main+xml":   familyWord,
	ctSML + "sheet.main+xml":                                           familySheet,
	ctSML + "template.main+xml":                                        familySheet,
	"application/vnd.ms-excel.sheet.macroenabled.main+xml":             familySheet,
	"application/vnd.ms-excel.template.macroenabled.main+xml":          familySheet,
	ctPML + "presentation.main+xml":                                    familySlides,
	ctPML + "template.main+xml":                                        familySlides,
	ctPML + "slideshow.main+xml":                                       familySlides,
	"application/vnd.ms-powerpoint.presentation.macroenabled.main+xml": familySlides,
	"application/vnd.ms-powerpoint.slideshow.macroenabled.main+xml":    familySlides,
	"application/vnd.ms-powerpoint.template.macroenabled.main+xml":     familySlides,
}

// ooxmlParts are the content types of the other parts read, per family,
// in reading order (lower-cased).
var ooxmlParts = map[ooxmlFamily][]string{
	familyWord:   {ctWML + "footnotes+xml", ctWML + "endnotes+xml", ctWML + "header+xml", ctWML + "footer+xml"},
	familySheet:  {ctSML + "sharedstrings+xml", ctSML + "worksheet+xml"},
	familySlides: {ctPML + "slide+xml", ctPML + "notesslide+xml"},
}

// readOOXML reads an OOXML package: the parts named by Override entries of
// [Content_Types].xml whose content type is on the lists above. Default
// entries are ignored, relationships are never read.
func (o *officeDoc) readOOXML() error {
	types := &contentTypes{doc: o, byType: map[string][]*zip.File{}}
	if err := o.readXML("[Content_Types].xml", o.index["[content_types].xml"], types); err != nil {
		return err
	}
	if types.main == nil {
		return errors.New("office: OOXML without a main part")
	}
	var h xmlHandler
	var sheet *sheetText
	switch types.family {
	case familyWord:
		h = &wordText{sink: o.sink}
	case familySheet:
		sheet = &sheetText{sink: o.sink, numbers: newTextSink(o.sink.max)}
		h = sheet
	case familySlides:
		h = &slideText{sink: o.sink}
	}
	err := o.readXML(types.mainName, types.main, h)
	for _, ct := range ooxmlParts[types.family] {
		if err != nil {
			break
		}
		files := types.byType[ct]
		sort.Slice(files, func(i, j int) bool { return naturalLess(files[i].Name, files[j].Name) })
		for _, f := range files {
			if err = o.readXML(f.Name, f, h); err != nil {
				break
			}
			if err = o.sink.newline(); err != nil {
				break
			}
		}
	}
	if sheet != nil && (err == nil || errors.Is(err, errDocLimit)) {
		// Numbers come after all strings, so a numeric sheet cannot push
		// the strings out.
		if sheet.numbersFull {
			o.limited = true
		}
		if nerr := o.sink.newline(); nerr != nil {
			return nerr
		}
		if nerr := o.sink.write(sheet.numbers.b.String()); nerr != nil {
			return nerr
		}
	}
	return err
}

// contentTypes collects the parts named by the Override entries.
type contentTypes struct {
	doc      *officeDoc
	family   ooxmlFamily
	main     *zip.File
	mainName string
	byType   map[string][]*zip.File
	seen     map[*zip.File]bool
}

func (c *contentTypes) start(e xml.StartElement) (bool, error) {
	if e.Name.Space != nsContentTypes || e.Name.Local != "Override" {
		return false, nil
	}
	var name, ct string
	for _, a := range e.Attr {
		switch a.Name.Local {
		case "PartName":
			name = a.Value
		case "ContentType":
			ct = strings.ToLower(strings.TrimSpace(a.Value))
		}
	}
	family, isMain := ooxmlMain[ct]
	wanted := isMain
	if !isMain {
		for _, list := range ooxmlParts {
			for _, t := range list {
				wanted = wanted || t == ct
			}
		}
	}
	if !wanted {
		return false, nil
	}
	f, err := c.doc.lookup(name)
	if err != nil {
		return false, err
	}
	if isMain {
		if c.main != nil || c.family != 0 {
			return false, errors.New("office: two OOXML main parts")
		}
		c.family = family
		if f == nil {
			return false, errors.New("office: OOXML main part missing")
		}
		c.main, c.mainName = f, f.Name
		return false, nil
	}
	if f == nil {
		return false, nil // a listed part missing from the ZIP is skipped
	}
	if c.seen == nil {
		c.seen = map[*zip.File]bool{}
	}
	if !c.seen[f] && len(c.seen) < maxOfficeEntries {
		c.seen[f] = true
		c.byType[ct] = append(c.byType[ct], f)
	}
	return false, nil
}

func (c *contentTypes) end(xml.EndElement) error { return nil }
func (c *contentTypes) text([]byte) error        { return nil }

// lookup finds the ZIP entry of a PartName, by its raw and its
// percent-decoded spelling (both lower-cased, without the leading '/').
// Two different entries for the two spellings make the package ambiguous.
// A missing entry is nil.
func (o *officeDoc) lookup(partName string) (*zip.File, error) {
	raw := strings.TrimPrefix(partName, "/")
	f := o.index[strings.ToLower(raw)]
	if dec, err := url.PathUnescape(raw); err == nil {
		g := o.index[strings.ToLower(dec)]
		switch {
		case f == nil:
			f = g
		case g != nil && g != f:
			return nil, errors.New("office: ambiguous part name")
		}
	}
	return f, nil
}

// naturalLess orders names with their digit runs compared as numbers, so
// slide2 comes before slide10.
func naturalLess(a, b string) bool {
	for a != "" && b != "" {
		da, db := digitPrefix(a), digitPrefix(b)
		if da > 0 && db > 0 {
			na, nb := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func digitPrefix(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}

// isFallback reports an mc:Fallback element, whose subtree repeats the
// content of mc:Choice (text boxes would come twice).
func isFallback(n xml.Name) bool { return n.Space == nsMC && n.Local == "Fallback" }

// wordText takes the text of WordprocessingML parts.
type wordText struct {
	sink *textSink
	inT  int // depth inside w:t
}

func (w *wordText) resetPart() { w.inT = 0 }

func (w *wordText) start(e xml.StartElement) (bool, error) {
	if isFallback(e.Name) {
		return true, nil
	}
	if !nsWord[e.Name.Space] {
		return false, nil
	}
	switch e.Name.Local {
	case "moveFrom", "delText", "instrText":
		return true, nil
	case "t":
		w.inT++
	case "tab", "ptab":
		return false, w.sink.write("\t")
	case "br", "cr":
		return false, w.sink.newline()
	case "noBreakHyphen":
		return false, w.sink.write("-")
	}
	return false, nil
}

func (w *wordText) end(e xml.EndElement) error {
	if !nsWord[e.Name.Space] {
		return nil
	}
	switch e.Name.Local {
	case "t":
		w.inT--
	case "p":
		return w.sink.newline()
	}
	return nil
}

func (w *wordText) text(b []byte) error {
	if w.inT > 0 {
		return w.sink.writeBytes(b)
	}
	return nil
}

// sheetText takes the text of SpreadsheetML parts: sheet names of the
// workbook, shared strings, and the cells of worksheets that hold their
// own text (inline strings, formula results, dates). Numbers go to their
// own sink, written after all strings.
type sheetText struct {
	sink    *textSink
	numbers *textSink
	cell    string // t of the current cell, "" outside a cell
	inCell  bool
	inV     bool
	inT     bool
	inIs    bool
	inSI    bool
	// numbersFull is set when the numbers sink reached its cap.
	numbersFull bool
}

// resetPart clears the state of the cell and string being read; the
// numbers sink and numbersFull belong to the document.
func (s *sheetText) resetPart() {
	s.cell, s.inCell, s.inV, s.inT, s.inIs, s.inSI = "", false, false, false, false, false
}

func (s *sheetText) start(e xml.StartElement) (bool, error) {
	if isFallback(e.Name) {
		return true, nil
	}
	if !nsSheet[e.Name.Space] {
		return false, nil
	}
	switch e.Name.Local {
	case "sheet":
		for _, a := range e.Attr {
			if a.Name.Local == "name" && a.Name.Space == "" {
				if err := s.sink.write(a.Value); err != nil {
					return false, err
				}
				return false, s.sink.newline()
			}
		}
	case "rPh", "f", "headerFooter":
		return true, nil
	case "si":
		s.inSI = true
	case "c":
		s.cell = "n"
		for _, a := range e.Attr {
			if a.Name.Local == "t" && a.Name.Space == "" {
				s.cell = a.Value
			}
		}
		switch s.cell {
		case "s", "b", "e":
			return true, nil // shared strings come from their part
		}
		s.inCell = true
	case "is":
		s.inIs = true
	case "v":
		s.inV = true
	case "t":
		s.inT = true
	}
	return false, nil
}

func (s *sheetText) end(e xml.EndElement) error {
	if !nsSheet[e.Name.Space] {
		return nil
	}
	switch e.Name.Local {
	case "si":
		s.inSI = false
		return s.sink.newline()
	case "c":
		s.inCell = false
		if s.cell != "n" {
			return s.sink.write("\t")
		}
	case "row":
		return s.sink.newline()
	case "is":
		s.inIs = false
	case "v":
		s.inV = false
	case "t":
		s.inT = false
	}
	return nil
}

func (s *sheetText) text(b []byte) error {
	switch {
	case s.inSI && s.inT:
		return s.sink.writeBytes(b)
	case !s.inCell:
		return nil
	case s.inIs && s.inT && s.cell == "inlineStr":
		return s.sink.writeBytes(b)
	case s.inV && (s.cell == "str" || s.cell == "d"):
		return s.sink.writeBytes(b)
	case s.inV && s.cell == "n" && !s.numbersFull:
		// A full numbers sink leaves the rest of the numbers out; the
		// document goes on for its strings.
		if s.numbers.writeBytes(b) != nil || s.numbers.write(" ") != nil {
			s.numbersFull = true
		}
	}
	return nil
}

// slideText takes the text of PresentationML parts (DrawingML text).
type slideText struct {
	sink *textSink
	inT  int
}

func (s *slideText) resetPart() { s.inT = 0 }

func (s *slideText) start(e xml.StartElement) (bool, error) {
	if isFallback(e.Name) {
		return true, nil
	}
	if !nsDraw[e.Name.Space] {
		return false, nil
	}
	switch e.Name.Local {
	case "t":
		s.inT++
	case "br":
		return false, s.sink.newline()
	}
	return false, nil
}

func (s *slideText) end(e xml.EndElement) error {
	if !nsDraw[e.Name.Space] {
		return nil
	}
	switch e.Name.Local {
	case "t":
		s.inT--
	case "p":
		return s.sink.newline()
	}
	return nil
}

func (s *slideText) text(b []byte) error {
	if s.inT > 0 {
		return s.sink.writeBytes(b)
	}
	return nil
}
