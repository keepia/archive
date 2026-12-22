package attachtext

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ODF namespaces.
const (
	nsODFText     = "urn:oasis:names:tc:opendocument:xmlns:text:1.0"
	nsODFTable    = "urn:oasis:names:tc:opendocument:xmlns:table:1.0"
	nsODFOffice   = "urn:oasis:names:tc:opendocument:xmlns:office:1.0"
	nsODFStyle    = "urn:oasis:names:tc:opendocument:xmlns:style:1.0"
	nsODFManifest = "urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"
)

// odfTypes are the ODF types of the mimetype entry that mark a package as
// one read here.
var odfTypes = map[string]bool{
	"application/vnd.oasis.opendocument.text":                  true,
	"application/vnd.oasis.opendocument.text-template":         true,
	"application/vnd.oasis.opendocument.spreadsheet":           true,
	"application/vnd.oasis.opendocument.spreadsheet-template":  true,
	"application/vnd.oasis.opendocument.presentation":          true,
	"application/vnd.oasis.opendocument.presentation-template": true,
}

// odfMarker returns the ODF type of the package's mimetype entry, "" if it
// has none of odfTypes.
func (o *officeDoc) odfMarker() (string, error) {
	f := o.index["mimetype"]
	if f == nil {
		return "", nil
	}
	r, _, err := o.open(f)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(r, maxMimetypeBytes))
	if err != nil {
		return "", fmt.Errorf("office: mimetype: %w", err)
	}
	t := strings.ToLower(string(bytes.TrimSpace(b)))
	if !odfTypes[t] {
		return "", nil
	}
	return t, nil
}

// readODF reads an ODF package: the manifest for encryption, then
// content.xml, and for text documents the headers and footers in
// styles.xml.
func (o *officeDoc) readODF(mimetype string) error {
	if f := o.index["meta-inf/manifest.xml"]; f != nil {
		m := &odfManifest{}
		if err := o.readXML(f.Name, f, m); err != nil {
			return err
		}
		if m.encrypted {
			return errEncrypted
		}
	}
	content := o.index["content.xml"]
	if content == nil {
		return errors.New("office: ODF without content.xml")
	}
	sheet := strings.HasPrefix(mimetype, "application/vnd.oasis.opendocument.spreadsheet")
	if err := o.readXML(content.Name, content, &odfText{sink: o.sink, sheetNames: sheet}); err != nil {
		return err
	}
	if !strings.HasPrefix(mimetype, "application/vnd.oasis.opendocument.text") {
		return nil
	}
	styles := o.index["styles.xml"]
	if styles == nil {
		return nil
	}
	if err := o.sink.newline(); err != nil {
		return err
	}
	return o.readXML(styles.Name, styles, &odfText{sink: o.sink, onlyHeaders: true})
}

// odfManifest looks for encryption data in META-INF/manifest.xml: a
// password-protected document or whole-package encryption.
type odfManifest struct{ encrypted bool }

func (m *odfManifest) start(e xml.StartElement) (bool, error) {
	if e.Name.Space == nsODFManifest && e.Name.Local == "encryption-data" {
		m.encrypted = true
		return true, nil
	}
	return false, nil
}

func (m *odfManifest) end(xml.EndElement) error { return nil }
func (m *odfManifest) text([]byte) error        { return nil }

// odfText takes the character data inside text:p and text:h. With
// onlyHeaders (styles.xml) only inside the header and footer elements.
type odfText struct {
	sink        *textSink
	sheetNames  bool // take table:table/@table:name (spreadsheets)
	onlyHeaders bool
	para        int // depth inside text:p and text:h
	headers     int // depth inside style:header and the like
}

// odfSkipped are subtrees left out: deleted text of tracked changes,
// comments, note citations, scripts and forms.
var odfSkipped = map[xml.Name]bool{
	{Space: nsODFText, Local: "tracked-changes"}: true,
	{Space: nsODFOffice, Local: "annotation"}:    true,
	{Space: nsODFText, Local: "note-citation"}:   true,
	{Space: nsODFOffice, Local: "scripts"}:       true,
	{Space: nsODFOffice, Local: "forms"}:         true,
}

// odfHeaders are the elements of styles.xml whose text is read.
var odfHeaders = map[string]bool{
	"header": true, "footer": true, "header-left": true, "footer-left": true, "header-first": true, "footer-first": true,
}

func (t *odfText) start(e xml.StartElement) (bool, error) {
	if odfSkipped[e.Name] {
		return true, nil
	}
	switch e.Name.Space {
	case nsODFStyle:
		if odfHeaders[e.Name.Local] {
			t.headers++
		}
	case nsODFTable:
		if e.Name.Local == "table" && t.sheetNames {
			for _, a := range e.Attr {
				if a.Name.Space == nsODFTable && a.Name.Local == "name" {
					if err := t.sink.write(a.Value); err != nil {
						return false, err
					}
					return false, t.sink.newline()
				}
			}
		}
	case nsODFText:
		if !t.reading() && e.Name.Local != "p" && e.Name.Local != "h" {
			return false, nil
		}
		switch e.Name.Local {
		case "p", "h":
			if t.onlyHeaders && t.headers == 0 {
				return false, nil
			}
			t.para++
		case "s":
			// One space, whatever its text:c: never expanded.
			return false, t.sink.write(" ")
		case "tab":
			return false, t.sink.write("\t")
		case "line-break":
			return false, t.sink.newline()
		}
	}
	return false, nil
}

// reading reports whether character data is taken here.
func (t *odfText) reading() bool { return t.para > 0 }

func (t *odfText) end(e xml.EndElement) error {
	switch e.Name.Space {
	case nsODFStyle:
		if odfHeaders[e.Name.Local] {
			t.headers--
		}
	case nsODFText:
		if (e.Name.Local == "p" || e.Name.Local == "h") && t.para > 0 {
			t.para--
			return t.sink.newline()
		}
	}
	return nil
}

func (t *odfText) text(b []byte) error {
	if t.reading() {
		return t.sink.writeBytes(b)
	}
	return nil
}
