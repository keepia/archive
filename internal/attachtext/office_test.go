package attachtext

import (
	"context"
	"strings"
	"testing"
	"time"

	ot "github.com/pklnx/archivum/internal/attachtext/officetest"
)

const (
	ctDOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	ctXLSX = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	ctPPTX = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	ctODT  = "application/vnd.oasis.opendocument.text"
)

// noOfficeDeadline gives the Office reader a context without a deadline of
// its own for the rest of the test: it still ends with the parent's cancel
// or deadline, but officeTimeout cannot expire. Tests that are not about
// the deadline use it, so a slow machine (the race detector on a CI runner
// reading tens of MiB) cannot turn their result into StatusTimeout. Tests
// about the deadline set officeHooks.withTimeout themselves, after any call
// of this.
func noOfficeDeadline(t *testing.T) {
	t.Helper()
	setOfficeHook(t, &officeHooks.withTimeout, func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	})
}

// readOffice reads data as a declared Office file, with no Office deadline
// (noOfficeDeadline).
func readOffice(t *testing.T, data []byte) Result {
	t.Helper()
	noOfficeDeadline(t)
	res, err := shared.Office(context.Background(), data, ctDOCX)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Office {
		t.Errorf("Office not set: %+v", res.Status)
	}
	return res
}

// wantWords checks that every word of want is in text and none of absent,
// each in a subtest of its own.
func wantWords(t *testing.T, text string, want, absent []string) {
	t.Helper()
	for _, w := range want {
		t.Run("has "+w, func(t *testing.T) {
			if !strings.Contains(text, w) {
				t.Errorf("%q missing from %q", w, text)
			}
		})
	}
	for _, w := range absent {
		t.Run("not "+w, func(t *testing.T) {
			if strings.Contains(text, w) {
				t.Errorf("%q found in %q", w, text)
			}
		})
	}
}

// textBox is a DrawingML text box in a DOCX, with its VML fallback, which
// repeats the text.
func textBox(word string) string {
	return `<w:p><w:r><mc:AlternateContent><mc:Choice Requires="wps"><w:drawing><wps:wsp><wps:txbx><w:txbxContent>` + ot.P(word) +
		`</w:txbxContent></wps:txbx></wps:wsp></w:drawing></mc:Choice><mc:Fallback><w:pict><v:shape><v:textbox><w:txbxContent>` + ot.P(word) +
		`</w:txbxContent></v:textbox></v:shape></w:pict></mc:Fallback></mc:AlternateContent></w:r></w:p>`
}

func docxBody() string {
	return ot.P("Bodyword", " second") +
		`<w:tbl><w:tr><w:tc>` + ot.P("Tablecell") + `</w:tc></w:tr></w:tbl>` +
		textBox("Textboxword") +
		`<w:p><w:ins><w:r><w:t>Insertedword</w:t></w:r></w:ins><w:del><w:r><w:delText>Deletedword</w:delText></w:r></w:del></w:p>` +
		`<w:p><w:moveFrom><w:r><w:t>Movedaway</w:t></w:r></w:moveFrom><w:moveTo><w:r><w:t>Movedhere</w:t></w:r></w:moveTo></w:p>` +
		`<w:p><w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText>HYPERLINK "https://example.invalid/fieldcode"</w:instrText></w:r>` +
		`<w:r><w:fldChar w:fldCharType="separate"/></w:r><w:r><w:t>Fieldresult</w:t></w:r><w:r><w:fldChar w:fldCharType="end"/></w:r></w:p>` +
		`<w:p><w:r><w:t>Tab</w:t><w:tab/><w:t>bed</w:t><w:br/><w:t>Broken</w:t><w:noBreakHyphen/><w:t>hyphen</w:t></w:r></w:p>`
}

func docxParts() []ot.Part {
	return []ot.Part{
		ot.WordPart("word/header1.xml", ot.Header, "hdr", ot.P("Headerword")),
		ot.WordPart("word/footer1.xml", ot.Footer, "ftr", ot.P("Footerword")),
		ot.WordPart("word/footnotes.xml", ot.Footnotes, "footnotes", `<w:footnote w:id="1">`+ot.P("Footnoteword")+`</w:footnote>`),
		ot.WordPart("word/endnotes.xml", ot.Endnotes, "endnotes", `<w:endnote w:id="1">`+ot.P("Endnoteword")+`</w:endnote>`),
		ot.WordPart("word/comments.xml", ot.Comments, "comments", `<w:comment w:id="0">`+ot.P("Commentword")+`</w:comment>`),
	}
}

var docxWant = []string{"Bodyword second", "Tablecell", "Textboxword", "Insertedword", "Movedhere", "Fieldresult", "Tab\tbed\nBroken-hyphen",
	"Headerword", "Footerword", "Footnoteword", "Endnoteword"}

var docxAbsent = []string{"Deletedword", "Movedaway", "fieldcode", "HYPERLINK", "Commentword"}

// TestOfficeFormats reads every format and variant and checks the words
// taken and left out.
//
// Counter-proofs: read w:moveFrom and "not Movedaway" fails; remove the
// mc:Fallback skip and "Textboxword once" fails; drop the decoded spelling
// in lookup and "decoded spelling" finds no text; drop the raw spelling
// and "raw spelling" finds no text; use NFC instead of NFKC and "NFKC"
// fails.
func TestOfficeFormats(t *testing.T) {
	t.Run("DOCX", func(t *testing.T) {
		res := readOffice(t, ot.DOCX(docxBody(), docxParts()...))
		if res.Status != StatusOK {
			t.Fatalf("status %s", res.Status)
		}
		wantWords(t, res.Text, docxWant, docxAbsent)
		t.Run("Textboxword once", func(t *testing.T) {
			if n := strings.Count(res.Text, "Textboxword"); n != 1 {
				t.Errorf("text box %d times in %q", n, res.Text)
			}
		})
		t.Run("order", func(t *testing.T) {
			if strings.Index(res.Text, "Bodyword") > strings.Index(res.Text, "Footnoteword") ||
				strings.Index(res.Text, "Footnoteword") > strings.Index(res.Text, "Headerword") {
				t.Errorf("order: %q", res.Text)
			}
		})
	})
	for _, v := range []struct{ name, ct string }{{"DOCM", ot.DocmMain}, {"DOTX", ot.DotxMain}} {
		t.Run(v.name, func(t *testing.T) {
			res := readOffice(t, ot.OOXML(ot.Part{Name: "word/document.xml", ContentType: v.ct, XML: ot.WordDocument(ot.P("Variantword"))}))
			if res.Status != StatusOK || res.Text != "Variantword" {
				t.Errorf("%s %q", res.Status, res.Text)
			}
		})
	}
	t.Run("Strict DOCX", func(t *testing.T) {
		doc := `<w:document xmlns:w="` + ot.NSWStrict + `"><w:body>` + ot.P("Strictword") + `</w:body></w:document>`
		res := readOffice(t, ot.OOXML(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: doc}))
		if res.Status != StatusOK || res.Text != "Strictword" {
			t.Errorf("%s %q", res.Status, res.Text)
		}
	})
	xlsx := func(t *testing.T, data []byte) {
		res := readOffice(t, data)
		if res.Status != StatusOK {
			t.Fatalf("status %s", res.Status)
		}
		wantWords(t, res.Text, []string{"Umsatzblatt", "Zweitblatt", "Sharedword", "Richword", "Inlineword", "Richinline", "Resultword", "2026-12-22", "1234.5"},
			[]string{"Phoneticword", "Formulaword", "#DIV/0!", "TRUE", "Footercode"})
		t.Run("numbers after strings", func(t *testing.T) {
			if strings.Index(res.Text, "1234.5") < strings.Index(res.Text, "Resultword") {
				t.Errorf("order: %q", res.Text)
			}
		})
		t.Run("shared string index not taken", func(t *testing.T) {
			if strings.Contains(res.Text, "7777") {
				t.Errorf("index in %q", res.Text)
			}
		})
	}
	sheetData := `<row r="1"><c r="A1" t="s"><v>7777</v></c><c r="B1" t="inlineStr"><is><t>Inlineword</t><r><t>Richinline</t></r></is></c>` +
		`<c r="C1" t="str"><f>CONCAT("Formulaword")</f><v>Resultword</v></c><c r="D1"><v>1234.5</v></c><c r="E1" t="b"><v>TRUE</v></c>` +
		`<c r="F1" t="e"><v>#DIV/0!</v></c><c r="G1" t="d"><v>2026-12-22</v></c></row>`
	shared := []string{`<t>Sharedword</t>`, `<r><t>Richword</t></r><rPh><t>Phoneticword</t></rPh>`}
	t.Run("XLSX", func(t *testing.T) {
		xlsx(t, ot.XLSX([]string{"Umsatzblatt", "Zweitblatt"}, shared, sheetData+`</sheetData><headerFooter><oddFooter>Footercode</oddFooter></headerFooter><sheetData>`))
	})
	t.Run("XLSM", func(t *testing.T) {
		xlsm := ot.OOXML(
			ot.Part{Name: "xl/workbook.xml", ContentType: ot.XlsmMain, XML: `<workbook xmlns="` + ot.NSS + `"><sheets><sheet name="Umsatzblatt"/><sheet name="Zweitblatt"/></sheets></workbook>`},
			ot.Part{Name: "xl/sharedStrings.xml", ContentType: ot.SharedString, XML: `<sst xmlns="` + ot.NSS + `"><si>` + shared[0] + `</si><si>` + shared[1] + `</si></sst>`},
			ot.Part{Name: "xl/worksheets/sheet1.xml", ContentType: ot.Worksheet, XML: `<worksheet xmlns="` + ot.NSS + `"><sheetData>` + sheetData + `</sheetData></worksheet>`},
		)
		xlsx(t, xlsm)
	})
	pptx := func(t *testing.T, data []byte) {
		res := readOffice(t, data)
		if res.Status != StatusOK {
			t.Fatalf("status %s", res.Status)
		}
		wantWords(t, res.Text, []string{"Slideone", "Slidetwo", "Slideten", "Notesword"}, []string{"Click to edit"})
		t.Run("natural order", func(t *testing.T) {
			if strings.Index(res.Text, "Slidetwo") > strings.Index(res.Text, "Slideten") {
				t.Errorf("order: %q", res.Text)
			}
		})
	}
	slides := []string{"Slideone", "Slidetwo", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "Slideten"}
	t.Run("PPTX", func(t *testing.T) { pptx(t, ot.PPTX(slides, []string{"Notesword"})) })
	t.Run("PPSX", func(t *testing.T) {
		pptx(t, ot.PPTXWith(ot.PpsxMain, slides, []string{"Notesword"}))
	})
	odtBody := `<office:text><text:h>Headingword</text:h><text:p>Para<text:s text:c="1000000"/>after<text:tab/>tabbed<text:line-break/>Next` +
		`<office:annotation><text:p>Annotationword</text:p></office:annotation>` +
		`<text:note><text:note-citation>Citationmark</text:note-citation><text:note-body><text:p>Noteword</text:p></text:note-body></text:note></text:p>` +
		`<text:tracked-changes><text:changed-region><text:deletion><text:p>Deletedodf</text:p></text:deletion></text:changed-region></text:tracked-changes>` +
		`<office:forms><text:p>Formword</text:p></office:forms><table:table table:name="Odttable"><table:table-row><table:table-cell><text:p>Odtcell</text:p></table:table-cell></table:table-row></table:table>` +
		`</office:text>`
	styles := `<style:master-page style:name="Standard"><style:header><text:p>Headerodf</text:p></style:header><style:footer-left><text:p>Footerodf</text:p></style:footer-left></style:master-page>` +
		`<style:master-page style:name="Other"><text:p>Notinheader</text:p></style:master-page>`
	for _, v := range []struct{ name, mt string }{{"ODT", ot.ODT}, {"OTT", ot.OTT}} {
		t.Run(v.name, func(t *testing.T) {
			res := readOffice(t, ot.ODF(v.mt, odtBody, ot.ODFOptions{Styles: styles}))
			if res.Status != StatusOK {
				t.Fatalf("status %s", res.Status)
			}
			wantWords(t, res.Text, []string{"Headingword", "Para after\ttabbed\nNext", "Noteword", "Odtcell", "Headerodf", "Footerodf"},
				[]string{"Annotationword", "Citationmark", "Deletedodf", "Formword", "Notinheader", "Odttable"})
			t.Run("text:s is one space", func(t *testing.T) {
				if len(res.Text) > 200 {
					t.Errorf("%d bytes", len(res.Text))
				}
			})
		})
	}
	t.Run("ODS", func(t *testing.T) {
		body := `<office:spreadsheet><table:table table:name="Tabelleeins"><table:table-row table:number-rows-repeated="1000"><table:table-cell table:number-columns-repeated="1000"><text:p>Repeatedcell</text:p></table:table-cell></table:table-row></table:table></office:spreadsheet>`
		res := readOffice(t, ot.ODF(ot.ODS, body, ot.ODFOptions{}))
		if res.Status != StatusOK {
			t.Fatalf("status %s", res.Status)
		}
		wantWords(t, res.Text, []string{"Tabelleeins", "Repeatedcell"}, nil)
		t.Run("repeated once", func(t *testing.T) {
			if n := strings.Count(res.Text, "Repeatedcell"); n != 1 {
				t.Errorf("%d times", n)
			}
		})
	})
	t.Run("ODP", func(t *testing.T) {
		body := `<office:presentation><draw:page draw:name="pageone"><draw:frame><draw:text-box><text:p>Slideodp</text:p></draw:text-box></draw:frame>` +
			`<presentation:notes><draw:frame><draw:text-box><text:p>Notesodp</text:p></draw:text-box></draw:frame></presentation:notes></draw:page></office:presentation>`
		res := readOffice(t, ot.ODF(ot.ODP, body, ot.ODFOptions{}))
		if res.Status != StatusOK {
			t.Fatalf("status %s", res.Status)
		}
		wantWords(t, res.Text, []string{"Slideodp", "Notesodp"}, []string{"pageone"})
	})
	space := ot.Part{Name: "word/document%20x.xml", PartName: "/word/document%20x.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Spaceword"))}
	t.Run("raw spelling", func(t *testing.T) {
		res := readOffice(t, ot.OOXML(space))
		if res.Status != StatusOK || res.Text != "Spaceword" {
			t.Errorf("%s %q", res.Status, res.Text)
		}
	})
	t.Run("decoded spelling", func(t *testing.T) {
		p := space
		p.Name = "word/document x.xml"
		res := readOffice(t, ot.OOXML(p))
		if res.Status != StatusOK || res.Text != "Spaceword" {
			t.Errorf("%s %q", res.Status, res.Text)
		}
	})
	t.Run("both spellings", func(t *testing.T) {
		p := space
		p.Name = "word/document x.xml"
		entries := ot.OOXMLEntries(space)
		entries = append(entries, ot.Entry{Name: p.Name, Data: []byte(p.XML)})
		if res := readOffice(t, ot.Zip(entries...)); res.Status != StatusFailed {
			t.Errorf("status %s", res.Status)
		}
	})
	t.Run("Default only", func(t *testing.T) {
		p := ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Defaultword")), NoOverride: true}
		if res := readOffice(t, ot.OOXML(p)); res.Status != StatusFailed {
			t.Errorf("status %s %q", res.Status, res.Text)
		}
	})
	t.Run("NFKC", func(t *testing.T) {
		res := readOffice(t, ot.DOCX(ot.P("Gru\u0308n \ufb01nden")))
		if res.Text != "Grün finden" {
			t.Errorf("%q", res.Text)
		}
	})
}
