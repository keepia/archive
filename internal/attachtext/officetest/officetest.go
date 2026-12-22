// Package officetest builds Office files in Go: valid OOXML (DOCX, XLSX,
// PPTX) and ODF (ODT, ODS, ODP) packages and hostile ones (decompression
// bombs, many entries, deep nesting, entity declarations, lying size
// fields). It is not a test package, so the tests of other packages can
// use it; nothing in the server imports it. No real documents and no user
// data: every text comes from the caller.
package officetest

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"fmt"
	"hash/crc32"
	"strings"
)

// Entry is one ZIP entry.
type Entry struct {
	Name string
	// Data is the unpacked content, or the packed bytes when Raw is set.
	Data []byte
	// Stored writes Data as is (method 0) instead of deflated.
	Stored bool
	// Raw means Data is already packed with Method; CRC and Size give the
	// unpacked CRC and size then.
	Raw    bool
	Method uint16
	CRC    uint32
	Size   uint64
	// Flags are the general purpose flags (bit 0: encrypted).
	Flags uint16
	// Declare, when set, makes the entry declare DeclaredSize as its
	// unpacked size instead of the real one.
	Declare      bool
	DeclaredSize uint64
}

// Zip returns a ZIP file of the entries, in order, with full control over
// methods, flags, declared sizes and duplicate names.
func Zip(entries ...Entry) []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		packed, method, crc, size := e.Data, e.Method, e.CRC, e.Size
		if !e.Raw {
			crc, size = crc32.ChecksumIEEE(e.Data), uint64(len(e.Data))
			if e.Stored {
				method = zip.Store
			} else {
				method, packed = zip.Deflate, Deflate(e.Data)
			}
		}
		if e.Declare {
			size = e.DeclaredSize
		}
		fh := &zip.FileHeader{Name: e.Name, Method: method, Flags: e.Flags, CRC32: crc,
			CompressedSize64: uint64(len(packed)), UncompressedSize64: size}
		fw, err := w.CreateRaw(fh)
		if err != nil {
			panic(err)
		}
		if _, err := fw.Write(packed); err != nil {
			panic(err)
		}
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// Deflate returns data packed with raw deflate.
func Deflate(data []byte) []byte {
	var b bytes.Buffer
	fw, err := flate.NewWriter(&b, flate.BestCompression)
	if err != nil {
		panic(err)
	}
	if _, err := fw.Write(data); err != nil {
		panic(err)
	}
	if err := fw.Close(); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// Namespaces and content types used in the fixtures.
const (
	NSW   = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	NSS   = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	NSA   = "http://schemas.openxmlformats.org/drawingml/2006/main"
	NSP   = "http://schemas.openxmlformats.org/presentationml/2006/main"
	NSMC  = "http://schemas.openxmlformats.org/markup-compatibility/2006"
	NSWPS = "http://schemas.microsoft.com/office/word/2010/wordprocessingShape"
	NSV   = "urn:schemas-microsoft-com:vml"
	// Strict variants.
	NSWStrict = "http://purl.oclc.org/ooxml/wordprocessingml/main"

	WML = "application/vnd.openxmlformats-officedocument.wordprocessingml."
	SML = "application/vnd.openxmlformats-officedocument.spreadsheetml."
	PML = "application/vnd.openxmlformats-officedocument.presentationml."

	DocxMain     = WML + "document.main+xml"
	DocmMain     = "application/vnd.ms-word.document.macroEnabled.main+xml"
	DotxMain     = WML + "template.main+xml"
	XlsxMain     = SML + "sheet.main+xml"
	XlsmMain     = "application/vnd.ms-excel.sheet.macroEnabled.main+xml"
	PptxMain     = PML + "presentation.main+xml"
	PpsxMain     = PML + "slideshow.main+xml"
	Header       = WML + "header+xml"
	Footer       = WML + "footer+xml"
	Footnotes    = WML + "footnotes+xml"
	Endnotes     = WML + "endnotes+xml"
	Comments     = WML + "comments+xml"
	SharedString = SML + "sharedStrings+xml"
	Worksheet    = SML + "worksheet+xml"
	Slide        = PML + "slide+xml"
	NotesSlide   = PML + "notesSlide+xml"
	SlideLayout  = PML + "slideLayout+xml"
	SlideMaster  = PML + "slideMaster+xml"
)

// Part is one XML part of an OOXML package.
type Part struct {
	Name        string // without the leading '/'
	ContentType string
	XML         string
	// PartName overrides the PartName written to [Content_Types].xml
	// (default "/" + Name); NoOverride leaves the part out of it.
	PartName   string
	NoOverride bool
	Stored     bool
	// Data, when set, is written instead of XML (for example UTF-16).
	Data []byte
}

// OOXML returns a package of the parts, the first being the main part,
// with [Content_Types].xml and a package relationship to the main part.
func OOXML(parts ...Part) []byte {
	return Zip(OOXMLEntries(parts...)...)
}

// OOXMLEntries returns the entries of OOXML, to add or change some.
func OOXMLEntries(parts ...Part) []Entry {
	var ct strings.Builder
	ct.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	ct.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`)
	ct.WriteString(`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`)
	ct.WriteString(`<Default Extension="xml" ContentType="application/xml"/>`)
	for _, p := range parts {
		if p.NoOverride {
			continue
		}
		name := p.PartName
		if name == "" {
			name = "/" + p.Name
		}
		fmt.Fprintf(&ct, `<Override PartName="%s" ContentType="%s"/>`, name, p.ContentType)
	}
	ct.WriteString(`</Types>`)
	entries := []Entry{{Name: "[Content_Types].xml", Data: []byte(ct.String())}}
	if len(parts) > 0 {
		rels := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
			`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
			`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="` + parts[0].Name + `"/>` +
			`</Relationships>`
		entries = append(entries, Entry{Name: "_rels/.rels", Data: []byte(rels)})
	}
	for _, p := range parts {
		data := p.Data
		if data == nil {
			data = []byte(p.XML)
		}
		entries = append(entries, Entry{Name: p.Name, Data: data, Stored: p.Stored})
	}
	return entries
}

const xmlDecl = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n"

// WordDocument wraps body (the content of w:body) in a w:document with
// the usual namespace declarations.
func WordDocument(body string) string {
	return xmlDecl + `<w:document xmlns:w="` + NSW + `" xmlns:mc="` + NSMC + `" xmlns:wps="` + NSWPS + `" xmlns:v="` + NSV +
		`" mc:Ignorable="wps"><w:body>` + body + `</w:body></w:document>`
}

// P returns a paragraph with one run per text.
func P(texts ...string) string {
	var b strings.Builder
	b.WriteString("<w:p>")
	for _, t := range texts {
		b.WriteString("<w:r><w:t xml:space=\"preserve\">" + t + "</w:t></w:r>")
	}
	b.WriteString("</w:p>")
	return b.String()
}

// DOCX returns a Word document with body as the content of w:body, plus
// further parts.
func DOCX(body string, parts ...Part) []byte {
	return OOXML(append([]Part{{Name: "word/document.xml", ContentType: DocxMain, XML: WordDocument(body)}}, parts...)...)
}

// WordPart returns a header, footer, footnotes or endnotes part whose root
// is the element root (hdr, ftr, footnotes, endnotes) holding body.
func WordPart(name, contentType, root, body string) Part {
	return Part{Name: name, ContentType: contentType,
		XML: xmlDecl + `<w:` + root + ` xmlns:w="` + NSW + `">` + body + `</w:` + root + `>`}
}

// XLSX returns a workbook with the given sheet names, shared strings and
// one worksheet per sheetData (the content of each sheet's sheetData).
func XLSX(names, shared []string, sheetData ...string) []byte {
	var wb strings.Builder
	wb.WriteString(xmlDecl + `<workbook xmlns="` + NSS + `"><sheets>`)
	for i, n := range names {
		fmt.Fprintf(&wb, `<sheet name="%s" sheetId="%d"/>`, n, i+1)
	}
	wb.WriteString(`</sheets></workbook>`)
	parts := []Part{{Name: "xl/workbook.xml", ContentType: XlsxMain, XML: wb.String()}}
	if shared != nil {
		var ss strings.Builder
		ss.WriteString(xmlDecl + `<sst xmlns="` + NSS + `">`)
		for _, s := range shared {
			ss.WriteString("<si>" + s + "</si>")
		}
		ss.WriteString(`</sst>`)
		parts = append(parts, Part{Name: "xl/sharedStrings.xml", ContentType: SharedString, XML: ss.String()})
	}
	for i, d := range sheetData {
		parts = append(parts, Part{Name: fmt.Sprintf("xl/worksheets/sheet%d.xml", i+1), ContentType: Worksheet,
			XML: xmlDecl + `<worksheet xmlns="` + NSS + `"><sheetData>` + d + `</sheetData></worksheet>`})
	}
	return OOXML(parts...)
}

// SlideXML returns a slide (or notes slide, with root "notes") whose shapes
// hold the texts, one paragraph each.
func SlideXML(root string, texts ...string) string {
	var b strings.Builder
	b.WriteString(xmlDecl + `<p:` + root + ` xmlns:p="` + NSP + `" xmlns:a="` + NSA + `"><p:cSld><p:spTree>`)
	for _, t := range texts {
		b.WriteString(`<p:sp><p:txBody><a:p><a:r><a:t>` + t + `</a:t></a:r></a:p></p:txBody></p:sp>`)
	}
	b.WriteString(`</p:spTree></p:cSld></p:` + root + `>`)
	return b.String()
}

// PPTX returns a presentation with one slide per text, notes slides with
// the notes (by index), and a layout and master with placeholder text.
func PPTX(slides, notes []string) []byte { return PPTXWith(PptxMain, slides, notes) }

// PPTXWith is PPTX with the given content type of the main part.
func PPTXWith(mainType string, slides, notes []string) []byte {
	parts := []Part{{Name: "ppt/presentation.xml", ContentType: mainType,
		XML: xmlDecl + `<p:presentation xmlns:p="` + NSP + `"/>`}}
	for i, s := range slides {
		parts = append(parts, Part{Name: fmt.Sprintf("ppt/slides/slide%d.xml", i+1), ContentType: Slide, XML: SlideXML("sld", s)})
	}
	for i, n := range notes {
		parts = append(parts, Part{Name: fmt.Sprintf("ppt/notesSlides/notesSlide%d.xml", i+1), ContentType: NotesSlide, XML: SlideXML("notes", n)})
	}
	parts = append(parts,
		Part{Name: "ppt/slideLayouts/slideLayout1.xml", ContentType: SlideLayout, XML: SlideXML("sldLayout", "Click to edit Master title style")},
		Part{Name: "ppt/slideMasters/slideMaster1.xml", ContentType: SlideMaster, XML: SlideXML("sldMaster", "Click to edit Master text styles")})
	return OOXML(parts...)
}

// ODF namespaces and types.
const (
	NSOffice       = "urn:oasis:names:tc:opendocument:xmlns:office:1.0"
	NSText         = "urn:oasis:names:tc:opendocument:xmlns:text:1.0"
	NSTable        = "urn:oasis:names:tc:opendocument:xmlns:table:1.0"
	NSStyle        = "urn:oasis:names:tc:opendocument:xmlns:style:1.0"
	NSDraw         = "urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"
	NSPresentation = "urn:oasis:names:tc:opendocument:xmlns:presentation:1.0"
	NSManifest     = "urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"

	ODT = "application/vnd.oasis.opendocument.text"
	OTT = "application/vnd.oasis.opendocument.text-template"
	ODS = "application/vnd.oasis.opendocument.spreadsheet"
	ODP = "application/vnd.oasis.opendocument.presentation"

	// ManifestDoctype is the DOCTYPE older OpenOffice.org files carry in
	// META-INF/manifest.xml.
	ManifestDoctype = `<!DOCTYPE manifest:manifest PUBLIC "-//OpenOffice.org//DTD Manifest 1.0//EN" "Manifest.dtd">`
)

// ODFOptions are the variants of an ODF package.
type ODFOptions struct {
	// Styles is the content of office:master-styles in styles.xml
	// (empty: no styles.xml).
	Styles string
	// Doctype puts ManifestDoctype into the manifest.
	Doctype bool
	// Encrypted adds manifest:encryption-data to content.xml's entry.
	Encrypted bool
	// Content, when set, replaces content.xml as is.
	Content []byte
}

// ODF returns an ODF package of the given type whose content.xml has body
// as the content of office:body.
func ODF(mimetype, body string, opt ODFOptions) []byte {
	ns := ` xmlns:office="` + NSOffice + `" xmlns:text="` + NSText + `" xmlns:table="` + NSTable + `" xmlns:style="` + NSStyle +
		`" xmlns:draw="` + NSDraw + `" xmlns:presentation="` + NSPresentation + `"`
	content := opt.Content
	if content == nil {
		content = []byte(xmlDecl + `<office:document-content` + ns + ` office:version="1.3"><office:body>` + body + `</office:body></office:document-content>`)
	}
	var m strings.Builder
	m.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	if opt.Doctype {
		m.WriteString(ManifestDoctype + "\n")
	}
	m.WriteString(`<manifest:manifest xmlns:manifest="` + NSManifest + `" manifest:version="1.3">`)
	m.WriteString(`<manifest:file-entry manifest:full-path="/" manifest:media-type="` + mimetype + `"/>`)
	m.WriteString(`<manifest:file-entry manifest:full-path="content.xml" manifest:media-type="text/xml">`)
	if opt.Encrypted {
		m.WriteString(`<manifest:encryption-data manifest:checksum-type="SHA1/1K" manifest:checksum="AAAA">` +
			`<manifest:algorithm manifest:algorithm-name="Blowfish CFB" manifest:initialisation-vector="AAAA"/>` +
			`<manifest:key-derivation manifest:key-derivation-name="PBKDF2" manifest:iteration-count="1024" manifest:salt="AAAA"/>` +
			`</manifest:encryption-data>`)
	}
	m.WriteString(`</manifest:file-entry></manifest:manifest>`)
	entries := []Entry{
		{Name: "mimetype", Data: []byte(mimetype), Stored: true},
		{Name: "content.xml", Data: content},
		{Name: "META-INF/manifest.xml", Data: []byte(m.String())},
	}
	if opt.Styles != "" {
		entries = append(entries, Entry{Name: "styles.xml", Data: []byte(xmlDecl + `<office:document-styles` + ns + `>` +
			`<office:styles/><office:master-styles>` + opt.Styles + `</office:master-styles></office:document-styles>`)})
	}
	return Zip(entries...)
}

// CFB returns the start of a compound file (the container of DOC, XLS,
// PPT and of password-protected OOXML files) naming the given streams in
// UTF-16LE. It is enough for format detection, not a readable file.
func CFB(names ...string) []byte {
	b := []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}
	b = append(b, make([]byte, 504)...)
	for _, n := range names {
		entry := make([]byte, 128)
		for i, r := range n {
			entry[2*i] = byte(r) //nolint:gosec // stream names are ASCII
		}
		b = append(b, entry...)
	}
	return b
}

// Nested returns a DOCX whose paragraph text sits depth elements deep,
// counting w:document as the first.
func Nested(depth int, word string) []byte {
	// w:document, w:body, w:p, w:r, w:t make 5; the rest are w:sdt and
	// w:sdtContent pairs or single w:sdtContent elements in between.
	inner := depth - 5
	open := strings.Repeat("<w:sdtContent>", inner)
	closeTags := strings.Repeat("</w:sdtContent>", inner)
	return DOCX(open + P(word) + closeTags)
}

// Laughs returns a DOCX whose document.xml declares the billion laughs
// entities in an internal DTD subset and uses the last one.
func Laughs() []byte {
	var d strings.Builder
	d.WriteString(`<?xml version="1.0"?>` + "\n" + `<!DOCTYPE w:document [` + "\n" + `<!ENTITY lol "lol">` + "\n")
	prev := "lol"
	for i := 1; i <= 9; i++ {
		name := fmt.Sprintf("lol%d", i)
		d.WriteString(`<!ENTITY ` + name + ` "` + strings.Repeat("&"+prev+";", 10) + `">` + "\n")
		prev = name
	}
	d.WriteString(`]>` + "\n")
	d.WriteString(`<w:document xmlns:w="` + NSW + `"><w:body>` + P("&lol9;") + `</w:body></w:document>`)
	return OOXML(Part{Name: "word/document.xml", ContentType: DocxMain, XML: d.String()})
}

// UTF16LE encodes s as UTF-16LE with a BOM (BMP characters only, as the
// fixtures need).
func UTF16LE(s string) []byte {
	b := []byte{0xff, 0xfe}
	for _, r := range s {
		if r > 0xffff {
			panic("officetest: UTF16LE takes BMP characters only")
		}
		b = append(b, byte(r), byte(r>>8)) //nolint:gosec // BMP only, checked above
	}
	return b
}

// BigDirectory returns a ZIP of the entries (packed as Zip does) whose
// central directory also lists fakes records with long names that point
// at the first local header, so that the file is about size bytes and
// its directory fills nearly all of it: what zip.NewReader allocates for
// the largest directory the entry cap allows. The fake records are never
// opened by a reader that only follows the package's own part names.
func BigDirectory(size, fakes int, entries ...Entry) []byte {
	le16 := func(b []byte, v int) []byte { return append(b, byte(v), byte(v>>8)) }                              //nolint:gosec // ZIP fields
	le32 := func(b []byte, v uint32) []byte { return append(b, byte(v), byte(v>>8), byte(v>>16), byte(v>>24)) } //nolint:gosec // ZIP fields
	var out, dir []byte
	for _, e := range entries {
		data, method, crc := e.Data, zip.Store, crc32.ChecksumIEEE(e.Data)
		if !e.Stored {
			data, method = Deflate(e.Data), zip.Deflate
		}
		off := uint32(len(out)) //nolint:gosec // fixture sizes
		out = le32(out, 0x04034b50)
		out = le16(out, 20)
		out = le16(out, 0)
		out = le16(out, int(method))
		out = le32(out, 0) // time and date
		out = le32(out, crc)
		out = le32(out, uint32(len(data)))   //nolint:gosec // fixture sizes
		out = le32(out, uint32(len(e.Data))) //nolint:gosec // fixture sizes
		out = le16(out, len(e.Name))
		out = le16(out, 0)
		out = append(out, e.Name...)
		out = append(out, data...)
		dir = central(dir, le16, le32, e.Name, method, crc, uint32(len(data)), uint32(len(e.Data)), off) //nolint:gosec // fixture sizes
	}
	nameLen := (size - len(out) - len(dir) - 22) / fakes
	nameLen -= 46
	for i := range fakes {
		name := fmt.Sprintf("fake/%08d/", i)
		name += strings.Repeat("n", max(0, nameLen-len(name)))
		dir = central(dir, le16, le32, name, zip.Store, 0, 0, 0, 0)
	}
	dirOff := len(out)
	out = append(out, dir...)
	n := len(entries) + fakes
	out = le32(out, 0x06054b50)
	out = le16(out, 0)
	out = le16(out, 0)
	out = le16(out, n)
	out = le16(out, n)
	out = le32(out, uint32(len(dir))) //nolint:gosec // fixture sizes
	out = le32(out, uint32(dirOff))   //nolint:gosec // fixture sizes
	return le16(out, 0)
}

func central(dir []byte, le16 func([]byte, int) []byte, le32 func([]byte, uint32) []byte, name string, method uint16, crc, csize, usize, off uint32) []byte {
	dir = le32(dir, 0x02014b50)
	dir = le16(dir, 20)
	dir = le16(dir, 20)
	dir = le16(dir, 0)
	dir = le16(dir, int(method))
	dir = le32(dir, 0)
	dir = le32(dir, crc)
	dir = le32(dir, csize)
	dir = le32(dir, usize)
	dir = le16(dir, len(name))
	dir = le16(dir, 0)
	dir = le16(dir, 0)
	dir = le16(dir, 0)
	dir = le16(dir, 0)
	dir = le32(dir, 0)
	dir = le32(dir, off)
	return append(dir, name...)
}
