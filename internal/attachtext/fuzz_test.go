package attachtext

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	ot "github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
)

// FuzzExtract feeds arbitrary bytes to PDFium. Every input returns, with a
// status, and only ok or truncated come with text. CI runs the seeds.
func FuzzExtract(f *testing.F) {
	valid := pdftest.Text("seed one", "seed two")
	real, err := os.ReadFile("testdata/invoice.pdf")
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range [][]byte{
		nil, []byte("%PDF-"), valid, real, pdftest.Truncated(valid), pdftest.Truncated(real),
		pdftest.XrefPastEnd(), pdftest.CyclicPages(), pdftest.NestedArrays(1000),
		readFixture(f, "testdata/encrypted-user.pdf"), readFixture(f, "testdata/encrypted-owner.pdf"),
		pdftest.Pages(50, func(int) string { return "p" }), pdftest.Bomb(4 << 20),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := shared.PDF(context.Background(), data)
		if err != nil {
			t.Fatal(err)
		}
		switch res.Status {
		case StatusOK, StatusTruncated:
			if !utf8.ValidString(res.Text) || strings.ContainsRune(res.Text, 0) || len(res.Text) > MaxText {
				t.Fatalf("bad text for status %s", res.Status)
			}
		case StatusNoText, StatusEncrypted, StatusFailed, StatusTimeout, StatusTooLarge:
			if res.Text != "" {
				t.Fatalf("status %s with text", res.Status)
			}
		default:
			t.Fatalf("status %q", res.Status)
		}
	})
}

// FuzzRender renders the first page of arbitrary bytes for OCR. Every
// input returns, and a rendered page is within the pixel cap, w*h bytes.
// CI runs the seeds.
func FuzzRender(f *testing.F) {
	for _, seed := range [][]byte{
		nil, []byte("%PDF-"), pdftest.Text("seed"), pdftest.Scan("seed"), pdftest.Truncated(pdftest.Scan("seed")),
		pdftest.HugePage(), pdftest.ImageBomb(30000, 4<<20), pdftest.Checkerboard(50, 40, 2), pdftest.Noise(30, 20),
		pdftest.Raw("0 0 0 0", ""), pdftest.Raw("0 0 -10 1e30", "0 g 0 0 5 5 re f"), pdftest.CyclicPages(), pdftest.XrefPastEnd(),
		pdftest.NestedArrays(1000), readFixture(f, "testdata/encrypted-user.pdf"),
	} {
		f.Add(seed)
	}
	c := pixelCap{pixels: ocrMaxPixels, side: ocrMaxSide}
	f.Fuzz(func(t *testing.T, data []byte) {
		pg, _, _, err := shared.pdf.renderPage(context.Background(), data, 0, c, pdfTimeout)
		if err != nil {
			if !errors.Is(err, errRenderFailed) && !errors.Is(err, errPageBroken) && !errors.Is(err, errNoSuchPage) {
				t.Fatalf("error %v", err)
			}
			return
		}
		if pg.w <= 0 || pg.h <= 0 || pg.w*pg.h > c.pixels || pg.w > c.side || pg.h > c.side || len(pg.pix) != pg.w*pg.h {
			t.Fatalf("page %dx%d, %d bytes", pg.w, pg.h, len(pg.pix))
		}
	})
}

// FuzzOffice feeds arbitrary bytes to the Office reader as a declared DOCX.
// Every input returns, with a status, and only ok or truncated come with
// text, which is valid UTF-8 without NUL and at most MaxText bytes. CI runs
// the seeds.
//
// Counter-proof: drop the cap in textSink.write and the cut in
// textSink.finish, and the seed with more than MaxText of text fails the
// length invariant. (NUL and invalid UTF-8 cannot pass: encoding/xml
// refuses both, so their seeds give failed.)
func FuzzOffice(f *testing.F) {
	docx := ot.DOCX(docxBody(), docxParts()...)
	for _, seed := range [][]byte{
		nil, []byte("PK\x03\x04"), docx, docx[:len(docx)/2], ot.CFB("EncryptedPackage"), ot.CFB("WordDocument"),
		ot.XLSX([]string{"s"}, []string{"<t>a</t>"}, `<row><c><v>1</v></c></row>`), ot.PPTX([]string{"a"}, []string{"b"}),
		ot.ODF(ot.ODT, `<office:text><text:p>a</text:p></office:text>`, ot.ODFOptions{Doctype: true}),
		ot.ODF(ot.ODT, "", ot.ODFOptions{Encrypted: true, Content: []byte("x")}),
		ot.Laughs(), ot.Nested(300, "deep"), ot.Bomb("w", ' ', 1<<24),
		docEntry(ot.UTF16LE(`<?xml version="1.0" encoding="UTF-16"?><w:document xmlns:w="`+ot.NSW+`"><w:body>`+ot.P("u16")+`</w:body></w:document>`), true),
		docEntry([]byte(ot.WordDocument(ot.P("bad \xff utf8"))), true),
		docEntry([]byte(ot.WordDocument(ot.P("nul \x00 byte"))), true),
		docEntry([]byte(ot.WordDocument(ot.P("nul &#0; reference"))), true),
		ot.DOCX(ot.P(strings.Repeat("long ", MaxText/5+200))),
		docEntry([]byte(ot.WordDocument(ot.P("a")+`<w:p`+strings.Repeat(` a="'>="`, maxXMLAttrs+1)+`/>`)), true),
		docEntry([]byte(ot.WordDocument(`<!-- > <a " --><?x > <a ' ?><w:p`+strings.Repeat(` a=""`, maxXMLAttrs+1)+`/>`)), true),
		// Small forms of the gate's hostile shapes: namespace
		// declarations over maxXMLNamespaces, and decoder errors that
		// quote a long name.
		docEntry(fuzzNamespaces(maxXMLNamespaces/maxXMLAttrs+1), false),
		docEntry([]byte(ot.WordDocument(ot.P("a&"+strings.Repeat("b", 1<<16)+";"))), false),
		docEntry([]byte(ot.WordDocument(ot.P("a")+"<"+strings.Repeat("\x80", 1<<16)+"/>")), false),
		docEntry([]byte(ot.WordDocument(ot.P("a")+"<"+strings.Repeat("b", 1<<15)+"></"+strings.Repeat("c", 1<<15)+">")), false),
		// XML declarations whose version or encoding the decoder would
		// quote with %q, over maxXMLProcInst, and a false processing
		// instruction after a comment.
		docEntry([]byte(ot.WordDocument(ot.P("a")+`<?xml version="`+strings.Repeat("\x80", maxXMLProcInst)+`"?>`+ot.P("b"))), false),
		docEntry([]byte(ot.WordDocument(ot.P("a")+`<?xml version="1.0" encoding="`+strings.Repeat("\x80", maxXMLProcInst)+`"?>`+ot.P("b"))), false),
		docEntry([]byte(ot.WordDocument(ot.P("a")+`<?xml version="1.0" encoding="ISO-8859-1"?>`+ot.P("b"))), false),
		docEntry([]byte(ot.WordDocument(`<!-- > <? --><w:p`+strings.Repeat(` a=""`, maxXMLAttrs+1)+`/>`)), true),
		docEntry([]byte(ot.WordDocument(`<!-- > <? --><w:p x="?>"`+strings.Repeat(` a=""`, maxXMLAttrs)+`/>`)), true),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := shared.Office(context.Background(), data, ctDOCX)
		if err != nil {
			t.Fatal(err)
		}
		switch res.Status {
		case StatusOK, StatusTruncated:
			if !utf8.ValidString(res.Text) || strings.ContainsRune(res.Text, 0) || len(res.Text) > MaxText || res.Text == "" {
				t.Fatalf("bad text for status %s", res.Status)
			}
		case StatusNoText, StatusEncrypted, StatusFailed, StatusTimeout, StatusTooLarge:
			if res.Text != "" {
				t.Fatalf("status %s with text", res.Status)
			}
		default:
			t.Fatalf("status %q", res.Status)
		}
	})
}

// fuzzNamespaces returns a document.xml with depth nested elements, each
// declaring maxXMLAttrs distinct prefixes.
func fuzzNamespaces(depth int) []byte {
	var b strings.Builder
	b.WriteString(ot.P("a"))
	k := 0
	for range depth {
		b.WriteString("<x")
		for range maxXMLAttrs {
			fmt.Fprintf(&b, ` xmlns:p%d="u"`, k)
			k++
		}
		b.WriteString(">")
	}
	b.WriteString(ot.P("b") + strings.Repeat("</x>", depth))
	return []byte(ot.WordDocument(b.String()))
}
