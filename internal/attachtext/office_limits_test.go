package attachtext

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	ot "github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
)

// setOfficeHook replaces one of officeHooks for the test.
func setOfficeHook[T any](t *testing.T, hook *T, f T) {
	t.Helper()
	old := *hook
	*hook = f
	t.Cleanup(func() { *hook = old })
}

// partReads records the largest count officeHooks.read reported per part.
type partReads struct {
	mu sync.Mutex
	n  map[string]int64
}

func recordReads(t *testing.T) *partReads {
	r := &partReads{n: map[string]int64{}}
	setOfficeHook(t, &officeHooks.read, func(part string, n int64) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.n[part] = max(r.n[part], n)
	})
	return r
}

func (r *partReads) get(part string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n[part]
}

func (r *partReads) sum() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var s int64
	for _, n := range r.n {
		s += n
	}
	return s
}

// docEntry returns a DOCX whose document.xml is data, stored or deflated.
func docEntry(data []byte, stored bool) []byte {
	entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain})
	entries[len(entries)-1] = ot.Entry{Name: "word/document.xml", Data: data, Stored: stored}
	return ot.Zip(entries...)
}

// sizedDoc returns a document.xml of exactly size bytes: before (body
// content), a paragraph whose attribute pads the size, then after.
func sizedDoc(size int, before, after string) string {
	head, tail := ot.WordSplit(before + `<w:p w:rsidR="`)
	rest := `"/>` + after + tail
	return head + strings.Repeat("x", size-len(head)-len(rest)) + rest
}

// sizedHeader is sizedDoc for a header part.
func sizedHeader(name string, size int) ot.Part {
	head := `<w:hdr xmlns:w="` + ot.NSW + `"><w:p w:rsidR="`
	tail := `"/></w:hdr>`
	return ot.Part{Name: name, ContentType: ot.Header, Stored: true, XML: head + strings.Repeat("x", size-len(head)-len(tail)) + tail}
}

// TestOfficeDetection checks that the content decides the format, never
// the name or type.
//
// Counter-proof: add application/zip to officeTypes and photos.zip gets a
// failed Result.
func TestOfficeDetection(t *testing.T) {
	docx := ot.DOCX(ot.P("Docxword"))
	noMarker := ot.Zip(ot.Entry{Name: "readme.txt", Data: []byte("plain")})
	polyglot := ot.Zip(append(ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Poly"))}),
		ot.Entry{Name: "mimetype", Data: []byte(ot.ODT), Stored: true}, ot.Entry{Name: "content.xml", Data: []byte("<x/>")})...)
	raw := message(
		attach(ctXLSX, "renamed.xlsx", docx),
		attach("application/octet-stream", "octet.docx", docx),
		attach("text/plain", "plain.docx", []byte("plain text named docx")),
		attach("application/octet-stream", "nomarker.docx", noMarker),
		attach(ctDOCX, "declared.docx", noMarker),
		attach("application/octet-stream", "old.docx", ot.CFB("WordDocument")),
		attach(ctDOCX, "poly.docx", polyglot),
		attach("application/zip", "photos.zip", noMarker),
		attach("application/pdf", "docx.pdf", docx),
		attach("application/octet-stream", "text.docx", []byte("not a zip")),
	)
	noOfficeDeadline(t)
	var lines []string
	for _, r := range extractMessage(t, raw) {
		lines = append(lines, fmt.Sprintf("%s %s %q office=%v", r.Filename, r.Status, r.Text, r.Office))
	}
	want := []string{
		`renamed.xlsx ok "Docxword" office=true`,
		`octet.docx ok "Docxword" office=true`,
		`plain.docx ok "plain text named docx" office=false`,
		`declared.docx failed "" office=true`,
		`poly.docx failed "" office=true`,
		`docx.pdf failed "" office=false`,
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestOfficeEncrypted checks the two kinds of password protection.
//
// Counter-proofs: drop the manifest check and the ODF cases give failed;
// reject every Directive and both DOCTYPE cases give failed.
func TestOfficeEncrypted(t *testing.T) {
	garbled := []byte("\x8f\x02garbled encrypted bytes, not XML")
	for _, c := range []struct {
		name string
		data []byte
		want Status
	}{
		{"CFB with EncryptedPackage", ot.CFB("EncryptionInfo", "EncryptedPackage"), StatusEncrypted},
		{"ODF encryption-data", ot.ODF(ot.ODT, "", ot.ODFOptions{Encrypted: true, Content: garbled}), StatusEncrypted},
		{"ODF encryption-data with DOCTYPE", ot.ODF(ot.ODT, "", ot.ODFOptions{Encrypted: true, Doctype: true, Content: garbled}), StatusEncrypted},
		{"ODT with DOCTYPE", ot.ODF(ot.ODT, `<office:text><text:p>Plainodt</text:p></office:text>`, ot.ODFOptions{Doctype: true}), StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			if res := readOffice(t, c.data); res.Status != c.want {
				t.Errorf("status %s, want %s", res.Status, c.want)
			}
		})
	}
}

// TestOfficeZipBombs checks the byte caps, counted as the XML decoder
// receives the bytes (officeHooks.read).
//
// Counter-proofs: (a) set maxOfficeRatio to 1e9 and the byte assertion
// fails; (b) drop the signature count and zipOpen is called; (c) cap on
// UncompressedSize64 and (c) fails; (d) return io.EOF instead of
// errOfficeLimit from capReader and record nothing, and (d) gives failed;
// (g) classify by errors.Is(err, errOfficeLimit) only, without the recorded
// error, and (g) gives failed; move the capReader before the transform and
// (g)'s token hook reports a token over the cap; (i) classify by the
// decoder's error only and both mid-rune cases give failed (the boundary
// variant stays truncated); hand out a whole buffer past the cap (no short
// read) and the exact byte counts fail; "exactly at the cap": hand out the
// limit at left == 0 without reading one more byte and the exact case gives
// truncated; "damage before the cap": return the sentinel together with the
// last bytes and it gives truncated.
func TestOfficeZipBombs(t *testing.T) {
	t.Run("a ratio bomb", func(t *testing.T) {
		reads := recordReads(t)
		// The run is in a field code, which is never taken, so the text
		// sink's cap does not stop it first.
		head, tail := ot.WordSplit(ot.P("first") + `<w:p><w:r><w:instrText>`)
		entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain})
		bomb := ot.BombEntry("word/document.xml", []byte(head), 'a', 1<<30, []byte(`</w:instrText></w:r></w:p>`+tail))
		entries[len(entries)-1] = bomb
		res := readOffice(t, ot.Zip(entries...))
		if res.Status != StatusTruncated || res.Text != "first" {
			t.Errorf("%s %q", res.Status, res.Text)
		}
		// max(1 MiB, 500 × packed bytes consumed), the packed bytes read in
		// 4 KiB steps: about 2 MiB, far below the part cap.
		n := reads.get("word/document.xml")
		t.Logf("packed %d bytes, read %d bytes", len(bomb.Data), n)
		if n < officeRatioFree || n > 4<<20 {
			t.Errorf("read %d bytes", n)
		}
	})
	t.Run("b too many entries", func(t *testing.T) {
		opened := false
		setOfficeHook(t, &officeHooks.zipOpen, func() { opened = true })
		var entries []ot.Entry
		for i := range maxOfficeEntries + 1 {
			entries = append(entries, ot.Entry{Name: fmt.Sprintf("e%05d", i), Stored: true})
		}
		if res := readOffice(t, ot.Zip(entries...)); res.Status != StatusTooLarge || opened {
			t.Errorf("%s, zip opened %v", res.Status, opened)
		}
	})
	t.Run("c declared 1 TiB", func(t *testing.T) {
		entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Smallword"))})
		entries[len(entries)-1].Declare, entries[len(entries)-1].DeclaredSize = true, 1<<40
		if res := readOffice(t, ot.Zip(entries...)); res.Status != StatusOK || res.Text != "Smallword" {
			t.Errorf("%s %q", res.Status, res.Text)
		}
	})
	t.Run("d declared 10 B", func(t *testing.T) {
		reads := recordReads(t)
		entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, Stored: true, XML: sizedDoc(20<<20, ot.P("Startword"), "")})
		entries[len(entries)-1].Declare, entries[len(entries)-1].DeclaredSize = true, 10
		res := readOffice(t, ot.Zip(entries...))
		if res.Status != StatusTruncated || res.Text != "Startword" || reads.get("word/document.xml") != maxOfficePartBytes {
			t.Errorf("%s %q, read %d", res.Status, res.Text, reads.get("word/document.xml"))
		}
	})
	t.Run("e total", func(t *testing.T) {
		reads := recordReads(t)
		// Seven deflated headers of exactly maxOfficePartBytes, packed about
		// 4:1 (four letters at random), so the file stays under
		// MaxOfficeSize and the ratio cap stays out of the way.
		h := sizedHeader("", maxOfficePartBytes)
		x := []byte(h.XML)
		rng := rand.New(rand.NewPCG(1, 2))
		for i := range x {
			if x[i] == 'x' {
				x[i] = "abcd"[rng.IntN(4)]
			}
		}
		var pb bytes.Buffer
		fw, _ := flate.NewWriter(&pb, flate.HuffmanOnly)
		_, _ = fw.Write(x)
		_ = fw.Close()
		packed := pb.Bytes()
		entries := ot.OOXMLEntries(append([]ot.Part{{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Totalword"))}},
			func() (p []ot.Part) {
				for i := range 7 {
					p = append(p, ot.Part{Name: fmt.Sprintf("word/header%d.xml", i+1), ContentType: ot.Header})
				}
				return p
			}()...)...)
		for i := range entries {
			if strings.HasPrefix(entries[i].Name, "word/header") {
				entries[i] = ot.Entry{Name: entries[i].Name, Raw: true, Method: zip.Deflate, Data: packed, Size: uint64(len(x))}
			}
		}
		var opened []string
		setOfficeHook(t, &officeHooks.part, func(name string) { opened = append(opened, name) })
		res := readOffice(t, ot.Zip(entries...))
		if res.Status != StatusTruncated || res.Text != "Totalword" || reads.sum() != maxOfficeBytes || reads.get("word/header7.xml") != 0 {
			t.Errorf("%s %q, read %d, header7 %d", res.Status, res.Text, reads.sum(), reads.get("word/header7.xml"))
		}
		// header6 reaches the total cap, which stops the document:
		// header7 is never opened.
		if last := opened[len(opened)-1]; last != "word/header6.xml" {
			t.Errorf("opened %v", opened)
		}
	})
	t.Run("f bomb without text", func(t *testing.T) {
		if res := readOffice(t, ot.Bomb("", ' ', 1<<30)); res.Status != StatusTooLarge || res.Text != "" {
			t.Errorf("%s %q", res.Status, res.Text)
		}
	})
	t.Run("g UTF-16 cut inside a rune", func(t *testing.T) {
		reads := recordReads(t)
		largest := 0
		setOfficeHook(t, &officeHooks.token, func(n int) { largest = max(largest, n) })
		word := "first"
		var head, tail string
		for {
			head, tail = ot.WordSplit(ot.P(word) + `<w:p><w:r><w:t>`)
			head = strings.Replace(head, `encoding="UTF-8"`, `encoding="UTF-16"`, 1)
			if (maxOfficePartBytes-len(head))%3 != 0 {
				break
			}
			word += "x"
		}
		cjk := strings.Repeat("中", (15<<20)/4) // 7.5 MiB in UTF-16, 11.25 MiB decoded
		data := ot.UTF16LE(head + cjk + `</w:t></w:r></w:p>` + tail)
		res := readOffice(t, docEntry(data, true))
		if res.Status != StatusTruncated || res.Text != word {
			t.Errorf("%s %q", res.Status, truncateText(res.Text, 40))
		}
		if n := reads.get("word/document.xml"); n != maxOfficePartBytes {
			t.Errorf("read %d", n)
		}
		if largest > maxOfficePartBytes {
			t.Errorf("token of %d bytes", largest)
		}
	})
	t.Run("h ratios of the fixtures", func(t *testing.T) {
		for name, data := range map[string][]byte{
			"DOCX": ot.DOCX(docxBody(), docxParts()...),
			"XLSX": ot.XLSX([]string{"a"}, []string{"<t>b</t>"}, `<row><c t="inlineStr"><is><t>c</t></is></c></row>`),
			"PPTX": ot.PPTX([]string{"a", "b"}, []string{"c"}),
			"ODT":  ot.ODF(ot.ODT, `<office:text><text:p>a</text:p></office:text>`, ot.ODFOptions{Styles: `<style:master-page/>`}),
			"long DOCX": ot.DOCX(strings.Repeat(ot.P("Rechnungsposition Menge Einzelpreis Gesamtpreis Mehrwertsteuer")+
				`<w:tbl><w:tr><w:tc><w:tcPr><w:tcW w:w="2000" w:type="dxa"/></w:tcPr>`+ot.P("Zelle")+`</w:tc></w:tr></w:tbl>`, 2000)),
		} {
			r := unpackRatio(t, data)
			t.Logf("%s: ratio %.1f", name, r)
			if r >= maxOfficeRatio {
				t.Errorf("%s: ratio %.1f", name, r)
			}
		}
		t.Logf("bomb: ratio %.1f", unpackRatio(t, ot.Bomb("w", 'a', 1<<26)))
	})
	cjkDoc := func(pad int, attr bool) (string, string) {
		word := "first" + strings.Repeat("x", pad)
		open := `<w:p><w:r><w:t>`
		closing := `</w:t></w:r></w:p>`
		if attr {
			open, closing = `<w:p w:rsidR="`, `"/>`
		}
		head, tail := ot.WordSplit(ot.P(word) + open)
		return head + strings.Repeat("中", 3<<20) + closing + tail, word
	}
	headLen := func(attr bool) int {
		open := `<w:p><w:r><w:t>`
		if attr {
			open = `<w:p w:rsidR="`
		}
		head, _ := ot.WordSplit(ot.P("first") + open)
		return len(head)
	}
	for _, c := range []struct {
		name   string
		attr   bool
		inRune bool
	}{{"i text node cut inside a rune", false, true}, {"i attribute cut inside a rune", true, true}, {"i text node cut at a rune boundary", false, false}} {
		t.Run(c.name, func(t *testing.T) {
			reads := recordReads(t)
			pad := 0
			for ((maxOfficePartBytes-headLen(c.attr)-pad)%3 != 0) != c.inRune {
				pad++
			}
			doc, word := cjkDoc(pad, c.attr)
			res := readOffice(t, docEntry([]byte(doc), true))
			if res.Status != StatusTruncated || !strings.HasPrefix(res.Text, word) || !utf8.ValidString(res.Text) {
				t.Errorf("%s %q", res.Status, truncateText(res.Text, 40))
			}
			if hasCJK := strings.Contains(res.Text, "中"); hasCJK != (!c.inRune && !c.attr) {
				t.Errorf("CJK text %v", hasCJK)
			}
			if n := reads.get("word/document.xml"); n != maxOfficePartBytes {
				t.Errorf("read %d", n)
			}
		})
	}
	t.Run("exactly at the cap", func(t *testing.T) {
		for _, c := range []struct {
			size int
			want Status
		}{{maxOfficePartBytes, StatusOK}, {maxOfficePartBytes + 1, StatusTruncated}} {
			reads := recordReads(t)
			res := readOffice(t, docEntry([]byte(sizedDoc(c.size, ot.P("Startword"), ot.P("Endword"))), true))
			if res.Status != c.want || res.Text != "Startword\nEndword" || reads.get("word/document.xml") != maxOfficePartBytes {
				t.Errorf("size %d: %s %q, read %d", c.size, res.Status, res.Text, reads.get("word/document.xml"))
			}
		}
	})
	t.Run("damage before the cap", func(t *testing.T) {
		// An undefined entity ends 100 bytes before the cap; the part goes
		// on past it.
		head, tail := ot.WordSplit(ot.P("Startword") + `<w:p w:rsidR="`)
		bad := `"/>` + ot.P("&x;")
		pad := maxOfficePartBytes - 100 - len(head) - len(bad)
		doc := head + strings.Repeat("x", pad) + bad + `<w:p w:rsidR="` + strings.Repeat("y", 1<<20) + `"/>` + tail
		if res := readOffice(t, docEntry([]byte(doc), true)); res.Status != StatusFailed {
			t.Errorf("%s %q", res.Status, res.Text)
		}
	})
}

// unpackRatio returns unpacked bytes / packed bytes over a ZIP's deflated
// entries.
func unpackRatio(t *testing.T, data []byte) float64 {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var packed, unpacked int64
	for _, f := range zr.File {
		if f.Method != zip.Deflate {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, rc)
		rc.Close()
		packed += int64(f.CompressedSize64) //nolint:gosec // fixture sizes
		unpacked += n
	}
	return float64(unpacked) / float64(packed)
}

// TestOfficeXMLAttacks checks the entity, DTD, depth, token and encoding
// rules.
//
// Counter-proofs: drop the '[' check and "unused entity" gives ok; reject
// every Directive and "public id" gives failed; use
// BOMOverride(unicode.UTF8.NewDecoder()) and "0xFF" gives too_large
// instead of failed; set maxXMLTokens to 1e9 and "tokens" gives no_text;
// never stop at maxXMLNamespaces and the four cases over that cap give ok;
// never subtract at an end tag and "siblings" gives truncated; count only
// prefixed declarations and the cases over the cap give ok; count only
// outside skipped subtrees and "over the cap in a skipped subtree" gives
// ok; wrap the decoder's error in classify and
// "decoder errors are not formatted" fails. Processing instructions: never
// cut at maxXMLProcInst and the cases over that cap, the long version and
// encoding and "the next part is read" give ok or failed; end one at any
// ">" and "> does not end it" gives ok; leave "=" uncounted in them and
// "= over the attribute cap" gives ok; let a "<" in a processing
// instruction not restart the tag scan and the two cases of a false one
// with "?>" in the first value give ok; drop the processing-instruction
// budget and "false one without ?> cuts" gives ok too; cut at maxXMLAttrs
// attributes instead of one more and the cases at the cap give truncated;
// bring back the strings.ToLower switch in charsetReader and "charset
// names are not copied" counts allocations.
func TestOfficeXMLAttacks(t *testing.T) {
	doc := func(prolog, body string) []byte {
		return ot.OOXML(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain,
			XML: `<?xml version="1.0"?>` + prolog + `<w:document xmlns:w="` + ot.NSW + `"><w:body>` + body + `</w:body></w:document>`})
	}
	public := `<!DOCTYPE w:document PUBLIC "-//Example//DTD Doc 1.0//EN" "doc.dtd">`
	for _, c := range []struct {
		name string
		data []byte
		want Status
	}{
		{"billion laughs", ot.Laughs(), StatusFailed},
		{"external entity", doc(`<!DOCTYPE w:document [<!ENTITY x SYSTEM "file:///etc/hostname">]>`, ot.P("&x;")), StatusFailed},
		{"unused entity", doc(`<!DOCTYPE w:document [<!ENTITY y "unused">]>`, ot.P("Bodyword")), StatusFailed},
		{"second DOCTYPE", doc(public+public, ot.P("Bodyword")), StatusFailed},
		{"DOCTYPE inside the root", doc("", public+ot.P("Bodyword")), StatusFailed},
		{"public id", doc(public, ot.P("Bodyword")), StatusOK},
		{"public id and entity", doc(public, ot.P("&x;")), StatusFailed},
		{"undefined entity", doc("", ot.P("&x;")), StatusFailed},
		{"depth 256", ot.Nested(maxXMLDepth, "Deepword"), StatusOK},
		{"depth 257", ot.Nested(maxXMLDepth+1, "Deepword"), StatusFailed},
		{"UTF-16LE with BOM", docEntry(ot.UTF16LE(`<?xml version="1.0" encoding="UTF-16"?><w:document xmlns:w="`+ot.NSW+`"><w:body>`+ot.P("Grüße 中文")+`</w:body></w:document>`), false), StatusOK},
		{"UTF-8 BOM", docEntry(append([]byte("\xef\xbb\xbf"), ot.WordDocument(ot.P("Bomword"))...), false), StatusOK},
		{"ISO-8859-1", docEntry([]byte(`<?xml version="1.0" encoding="ISO-8859-1"?><w:document xmlns:w="`+ot.NSW+`"><w:body>`+ot.P("Plainword")+`</w:body></w:document>`), false), StatusFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			reads := recordReads(t)
			res := readOffice(t, c.data)
			if res.Status != c.want || (c.want == StatusFailed && res.Text != "") {
				t.Errorf("status %s %q, want %s", res.Status, res.Text, c.want)
			}
			if c.name == "billion laughs" && reads.get("word/document.xml") > int64(len(c.data))+8<<10 {
				t.Errorf("read %d", reads.get("word/document.xml"))
			}
		})
	}
	t.Run("tokens", func(t *testing.T) {
		tokens := 0
		setOfficeHook(t, &officeHooks.token, func(int) { tokens++ })
		body := strings.Repeat("<a/>", maxXMLTokens/2+1)
		res := readOffice(t, docEntry([]byte(ot.WordDocument(body)), true))
		if res.Status != StatusTooLarge || tokens != maxXMLTokens {
			t.Errorf("%s, %d tokens", res.Status, tokens)
		}
	})
	t.Run("attributes per start tag", func(t *testing.T) {
		attrs := func(n int, attr string) string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, ` a%d="%s"`, i, attr)
			}
			return b.String()
		}
		after := `<w:r><w:t>Afterword</w:t></w:r></w:p>`
		for _, c := range []struct {
			name, body, text string
			want             Status
		}{
			{"at the cap", ot.P("Startword") + `<w:p` + attrs(maxXMLAttrs, "") + `>` + after, "Startword\nAfterword", StatusOK},
			{"quoted = and ' are values", ot.P("Startword") + `<w:p` + attrs(maxXMLAttrs, `x=y'=z`) + `>` + after, "Startword\nAfterword", StatusOK},
			{"quoted > does not end the tag", ot.P("Startword") + `<w:p` + attrs(maxXMLAttrs+1, `x>y`) + `>` + after, "Startword", StatusTruncated},
			{"= in comments and text", `<!--` + strings.Repeat(" a=b", 2*maxXMLAttrs) + `-->` + ot.P(strings.Repeat("x=", 2*maxXMLAttrs)+"Startword"), strings.Repeat("x=", 2*maxXMLAttrs) + "Startword", StatusOK},
			{"one over the cap", ot.P("Startword") + `<w:p` + attrs(maxXMLAttrs+1, "") + `>` + after, "Startword", StatusTruncated},
			{"over the cap before any text", `<w:p` + attrs(maxXMLAttrs+1, "") + `>` + after, "", StatusTooLarge},
			// A ">" and a quote inside other markup must not hide the
			// next start tag's attributes.
			{"after a comment with > and a quote", ot.P("Startword") + `<!-- > <a " -->` + `<w:p` + attrs(maxXMLAttrs+1, "") + `>` + after, "Startword", StatusTruncated},
			{"after a PI with > and a quote", ot.P("Startword") + `<?x > <a " ?>` + `<w:p` + attrs(maxXMLAttrs+1, "") + `>` + after, "Startword", StatusTruncated},
			{"after CDATA with > and a quote", ot.P("Startword") + `<w:p><w:r><w:t><![CDATA[Cdataword > <a "]]></w:t></w:r></w:p>` + `<w:p` + attrs(maxXMLAttrs+1, "") + `>` + after, "Startword\nCdataword > <a \"", StatusTruncated},
			// A "<?" after a ">" in a comment or CDATA section is no
			// processing instruction to the decoder; a "?>" in the next
			// start tag's first value must not end the count there.
			{"false PI from a comment, ?> in the first value, at the cap", ot.P("Startword") + `<!-- > <? -->` + `<w:p x="?>"` + attrs(maxXMLAttrs-1, "") + `>` + after, "Startword\nAfterword", StatusOK},
			{"false PI from a comment, ?> in the first value", ot.P("Startword") + `<!-- > <? -->` + `<w:p x="?>"` + attrs(maxXMLAttrs, "") + `>` + after, "Startword", StatusTruncated},
			{"false PI from CDATA, ?> in the first value", ot.P("Startword") + `<w:p><w:r><w:t><![CDATA[Cdataword > <?]]></w:t></w:r></w:p>` + `<w:p x="?>"` + attrs(maxXMLAttrs, "") + `>` + after, "Startword\nCdataword > <?", StatusTruncated},
		} {
			t.Run(c.name, func(t *testing.T) {
				res := readOffice(t, docEntry([]byte(ot.WordDocument(c.body)), true))
				if res.Status != c.want || res.Text != c.text {
					t.Errorf("%s %q", res.Status, res.Text)
				}
			})
		}
		t.Run("the next part is read", func(t *testing.T) {
			res := readOffice(t, ot.OOXML(
				ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Startword") + `<w:p` + attrs(maxXMLAttrs+1, "") + `>` + after)},
				ot.Part{Name: "word/header1.xml", ContentType: ot.Header, XML: `<w:hdr xmlns:w="` + ot.NSW + `">` + ot.P("Headerword") + `</w:hdr>`}))
			if res.Status != StatusTruncated || res.Text != "Startword\nHeaderword" {
				t.Errorf("%s %q", res.Status, res.Text)
			}
		})
	})
	t.Run("processing instructions", func(t *testing.T) {
		// pi returns a processing instruction of n bytes, "<?" and "?>"
		// included, with filler after open.
		pi := func(open string, n int, filler string) string {
			fill := strings.Repeat(filler, n)[:n-len(open)-len("<??>")]
			return `<?` + open + fill + `?>`
		}
		after := ot.P("Afterword")
		attrs := func(n int) string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, ` a%d=""`, i)
			}
			return b.String()
		}
		for _, c := range []struct {
			name, body, text string
			want             Status
		}{
			{"at the cap", ot.P("Startword") + pi("x ", maxXMLProcInst, "y") + after, "Startword\nAfterword", StatusOK},
			{"one over the cap", ot.P("Startword") + pi("x ", maxXMLProcInst+1, "y") + after, "Startword", StatusTruncated},
			{"over the cap before any text", pi("x ", maxXMLProcInst+1, "y") + after, "", StatusTooLarge},
			// The decoder ends a processing instruction only at "?>".
			{"> does not end it", ot.P("Startword") + pi("x ", maxXMLProcInst+1, ">") + after, "Startword", StatusTruncated},
			// The decoder would quote these with %q in its error.
			{"long version", ot.P("Startword") + pi(`xml version="`, maxXMLProcInst+1, "\x80") + after, "Startword", StatusTruncated},
			{"long encoding", ot.P("Startword") + pi(`xml version="1.0" encoding="`, maxXMLProcInst+1, "\x80") + after, "Startword", StatusTruncated},
			{"short bad version is damage", ot.P("Startword") + `<?xml version="1.1"?>` + after, "", StatusFailed},
			{"= count like attributes", ot.P("Startword") + `<?x` + strings.Repeat(" a=", maxXMLAttrs) + `?>` + after, "Startword\nAfterword", StatusOK},
			{"= over the attribute cap", ot.P("Startword") + `<?x` + strings.Repeat(" a=", maxXMLAttrs+1) + `?>` + after, "Startword", StatusTruncated},
			// A "<?" after a ">" in a comment is no processing
			// instruction to the decoder: the start tag after it
			// is still counted.
			{"false one after a comment", ot.P("Startword") + `<!-- > <? -->` + `<w:p` + attrs(maxXMLAttrs+1) + `>` + after, "Startword", StatusTruncated},
			// A false one with no "?>" within the cap cuts the part:
			// the safe side (see tagScan).
			{"false one without ?> cuts", ot.P("Startword") + `<!-- > <? -->` + `<!--` + strings.Repeat("y", maxXMLProcInst) + `-->` + after, "Startword", StatusTruncated},
		} {
			t.Run(c.name, func(t *testing.T) {
				res := readOffice(t, docEntry([]byte(ot.WordDocument(c.body)), true))
				if res.Status != c.want || res.Text != c.text {
					t.Errorf("%s %q", res.Status, res.Text)
				}
			})
		}
		t.Run("the next part is read", func(t *testing.T) {
			res := readOffice(t, ot.OOXML(
				ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Startword") + pi(`xml version="`, maxXMLProcInst+1, "\x80") + after)},
				ot.Part{Name: "word/header1.xml", ContentType: ot.Header, XML: `<w:hdr xmlns:w="` + ot.NSW + `">` + ot.P("Headerword") + `</w:hdr>`}))
			if res.Status != StatusTruncated || res.Text != "Startword\nHeaderword" {
				t.Errorf("%s %q", res.Status, res.Text)
			}
		})
		t.Run("charset names are not copied", func(t *testing.T) {
			for _, name := range []string{"UTF-8", "utf-16", "UTF-16le", "utf-16BE"} {
				if _, err := charsetReader(name, strings.NewReader("")); err != nil {
					t.Errorf("%s: %v", name, err)
				}
			}
			long := strings.Repeat("\x80", 1<<16)
			for _, name := range []string{"ISO-8859-1", "utf-8x", long} {
				if _, err := charsetReader(name, strings.NewReader("")); err == nil {
					t.Errorf("%.20q accepted", name)
				}
			}
			if n := testing.AllocsPerRun(10, func() { _, _ = charsetReader(long, nil) }); n != 0 {
				t.Errorf("%v allocations", n)
			}
		})
	})
	t.Run("namespace declarations held", func(t *testing.T) {
		// decls returns n distinct prefixed declarations from k on; with
		// def, the first one is a default declaration (xmlns="…").
		k := 0
		decls := func(n int, def bool) string {
			var b strings.Builder
			for i := range n {
				if def && i == 0 {
					b.WriteString(` xmlns="urn:d"`)
					continue
				}
				fmt.Fprintf(&b, ` xmlns:p%d="urn:%d"`, k, k)
				k++
			}
			return b.String()
		}
		// The root of WordDocument declares 4; three levels of
		// maxXMLAttrs and a fourth of last fill the cap at last = 1,020.
		nested := func(prefix string, last int, inner string) string {
			body := prefix
			for range 3 {
				body += `<x` + decls(maxXMLAttrs, false) + `>`
			}
			body += `<x` + decls(last, true) + `>` + inner + strings.Repeat(`</x>`, 4)
			return body
		}
		atCap := maxXMLNamespaces - 4 - 3*maxXMLAttrs
		after := ot.P("Afterword")
		for _, c := range []struct {
			name, body, text string
			want             Status
		}{
			{"at the cap", nested(ot.P("Startword"), atCap, ot.P("Innerword")) + after, "Startword\nInnerword\nAfterword", StatusOK},
			{"one over the cap", nested(ot.P("Startword"), atCap+1, ot.P("Innerword")) + after, "Startword", StatusTruncated},
			{"over the cap before any text", nested("", atCap+1, ot.P("Innerword")) + after, "", StatusTooLarge},
			{"over the cap in a skipped subtree", `<w:p><w:r><w:delText>` + nested("", atCap+1, "Deletedword") + `</w:delText></w:r></w:p>` + after, "", StatusTooLarge},
			// Declarations of closed elements are no longer held.
			{"siblings", ot.P("Startword") + strings.Repeat(`<x`+decls(maxXMLAttrs, false)+`/>`, 8) + after, "Startword\nAfterword", StatusOK},
		} {
			t.Run(c.name, func(t *testing.T) {
				res := readOffice(t, docEntry([]byte(ot.WordDocument(c.body)), true))
				if res.Status != c.want || res.Text != c.text {
					t.Errorf("%s %q", res.Status, res.Text)
				}
			})
		}
		t.Run("the next part is read", func(t *testing.T) {
			res := readOffice(t, ot.OOXML(
				ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(nested(ot.P("Startword"), atCap+1, ot.P("Innerword")))},
				ot.Part{Name: "word/header1.xml", ContentType: ot.Header, XML: `<w:hdr xmlns:w="` + ot.NSW + `">` + ot.P("Headerword") + `</w:hdr>`}))
			if res.Status != StatusTruncated || res.Text != "Startword\nHeaderword" {
				t.Errorf("%s %q", res.Status, res.Text)
			}
		})
	})
	t.Run("decoder errors are not formatted", func(t *testing.T) {
		name := strings.Repeat("Entityname", 1000)
		for _, body := range []string{ot.P("&" + name + ";"), `<` + name + `></` + name + `x>`} {
			o := &officeDoc{ctx: t.Context(), sink: newTextSink(MaxText)}
			err := o.read(docEntry([]byte(ot.WordDocument(body)), true))
			if !errors.Is(err, errXMLSyntax) || strings.Contains(err.Error(), "Entityname") {
				t.Errorf("error %.80q", err)
			}
		}
	})
	t.Run("0xFF", func(t *testing.T) {
		reads := recordReads(t)
		// The node ends below the part cap, so no cap cuts it (a node that
		// a cap cuts is dropped, whatever it holds).
		head, tail := ot.WordSplit(`<w:p><w:r><w:t>`)
		data := head + strings.Repeat("\xff", maxOfficePartBytes-4096) + `</w:t></w:r></w:p>` + tail
		res := readOffice(t, docEntry([]byte(data), true))
		if res.Status != StatusFailed || reads.get("word/document.xml") > maxOfficePartBytes {
			t.Errorf("%s, read %d", res.Status, reads.get("word/document.xml"))
		}
	})
}

// TestOfficeDamaged checks that damage anywhere fails the attachment.
//
// Counter-proof: treat an XML error as the end of the part and "unclosed
// XML" gives ok.
func TestOfficeDamaged(t *testing.T) {
	docx := ot.DOCX(ot.P("Bodyword"))
	xml := []byte(ot.WordDocument(ot.P("Bodyword")))
	flipped := ot.Deflate(xml)
	flipped[0] |= 0x06 // block type 3, which is reserved
	withDoc := func(e ot.Entry) []byte {
		entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain})
		entries[len(entries)-1] = e
		return ot.Zip(entries...)
	}
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"cut in half", docx[:len(docx)/2]},
		{"flipped deflate byte", withDoc(ot.Entry{Name: "word/document.xml", Raw: true, Method: zip.Deflate, Data: flipped, Size: uint64(len(xml))})},
		{"unclosed XML", withDoc(ot.Entry{Name: "word/document.xml", Data: xml[:len(xml)-20]})},
		{"duplicate names", ot.Zip(append(ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: string(xml)}),
			ot.Entry{Name: "Word/Document.xml", Data: xml})...)},
		{"encryption bit", withDoc(ot.Entry{Name: "word/document.xml", Data: xml, Flags: 1})},
		{"method 12", withDoc(ot.Entry{Name: "word/document.xml", Raw: true, Method: 12, Data: xml, Size: uint64(len(xml))})},
	} {
		t.Run(c.name, func(t *testing.T) {
			if res := readOffice(t, c.data); res.Status != StatusFailed || res.Text != "" {
				t.Errorf("%s %q", res.Status, res.Text)
			}
		})
	}
}

// TestOfficeTruncation checks the text cap: cut at a rune boundary before
// an umlaut that does not fit.
//
// Counter-proofs: cut the text in textSink.write by bytes (t[:room]) and
// the UTF-8 check fails; drop the cap in write and the cut in finish and
// the length check fails.
func TestOfficeTruncation(t *testing.T) {
	text := strings.Repeat("a", MaxText-1) + "ü" + strings.Repeat("b", 1000)
	res := readOffice(t, ot.DOCX(ot.P(text)))
	if res.Status != StatusTruncated || len(res.Text) > MaxText || !utf8.ValidString(res.Text) || res.Text != strings.Repeat("a", MaxText-1) {
		t.Errorf("%s, %d bytes, valid %v", res.Status, len(res.Text), utf8.ValidString(res.Text))
	}
	// A sheet of numbers only, more than the cap: the numbers' own sink
	// stops below the cap, so the text fits and only that sink can tell
	// that numbers are missing.
	cells := strings.Repeat(`<c><v>123456789</v></c>`, MaxText/10+10)
	res = readOffice(t, ot.XLSX(nil, nil, `<row>`+cells+`</row>`))
	if res.Status != StatusTruncated || len(res.Text) > MaxText || !strings.HasPrefix(res.Text, "123456789 123456789") {
		t.Errorf("numbers: %s, %d bytes, %.40q", res.Status, len(res.Text), res.Text)
	}
}

// cutInRune returns a part that the part cap cuts inside a rune of a text
// node opened at the end of head(pad), so the node is dropped and the
// text sink stays far from full; pad lets it shift the cut.
func cutInRune(head func(pad string) string, tail string) string {
	pad := ""
	for (maxOfficePartBytes-len(head(pad)))%3 == 0 {
		pad += "x"
	}
	return head(pad) + strings.Repeat("中", maxOfficePartBytes/3+1) + tail
}

// TestOfficePartStateReset checks that a part cut inside a text element
// leaves no state for the next part: text outside w:t, a:t or t there is
// left out.
//
// Counter-proofs: drop the resetPart call in readXML and all three cases
// take Leakword; drop it from one handler only and that case alone fails.
func TestOfficePartStateReset(t *testing.T) {
	const leak = `<x:o xmlns:x="urn:x">Leakword</x:o>`
	for _, c := range []struct {
		name  string
		parts []ot.Part
		text  string
	}{
		{"DOCX", []ot.Part{
			{Name: "word/document.xml", ContentType: ot.DocxMain, Stored: true, XML: cutInRune(func(pad string) string {
				head, _ := ot.WordSplit(ot.P("Startword"+pad) + `<w:p><w:r><w:t>`)
				return head
			}, `</w:t></w:r></w:p></w:body></w:document>`)},
			{Name: "word/header1.xml", ContentType: ot.Header, XML: `<w:hdr xmlns:w="` + ot.NSW + `"><w:p><w:r>` + leak + `</w:r></w:p>` + ot.P("Headerword") + `</w:hdr>`},
		}, "Headerword"},
		{"XLSX", []ot.Part{
			{Name: "xl/workbook.xml", ContentType: ot.XlsxMain, XML: `<workbook xmlns="` + ot.NSS + `"><sheets><sheet name="Startword" sheetId="1"/></sheets></workbook>`},
			{Name: "xl/sharedStrings.xml", ContentType: ot.SharedString, Stored: true, XML: cutInRune(func(pad string) string {
				return `<sst xmlns="` + ot.NSS + `"><si><t>` + pad + `</t></si><si><t>`
			}, `</t></si></sst>`)},
			{Name: "xl/worksheets/sheet1.xml", ContentType: ot.Worksheet, XML: `<worksheet xmlns="` + ot.NSS + `"><sheetData><row>` + leak +
				`<c t="inlineStr"><is><t>Cellword</t></is></c></row></sheetData></worksheet>`},
		}, "Cellword"},
		{"PPTX", []ot.Part{
			{Name: "ppt/presentation.xml", ContentType: ot.PptxMain, XML: `<p:presentation xmlns:p="` + ot.NSP + `"/>`},
			{Name: "ppt/slides/slide1.xml", ContentType: ot.Slide, Stored: true, XML: cutInRune(func(pad string) string {
				return `<p:sld xmlns:p="` + ot.NSP + `" xmlns:a="` + ot.NSA + `"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Startword` + pad + `</a:t></a:r></a:p><a:p><a:r><a:t>`
			}, `</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`)},
			{Name: "ppt/slides/slide2.xml", ContentType: ot.Slide, XML: `<p:sld xmlns:p="` + ot.NSP + `" xmlns:a="` + ot.NSA + `"><p:cSld><p:spTree>` + leak +
				`<p:sp><p:txBody><a:p><a:r><a:t>Slideword</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`},
		}, "Slideword"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := readOffice(t, ot.OOXML(c.parts...))
			if res.Status != StatusTruncated || !strings.Contains(res.Text, "Startword") || !strings.HasSuffix(res.Text, c.text) || strings.Contains(res.Text, "Leakword") {
				t.Errorf("%s %q", res.Status, res.Text)
			}
		})
	}
}

// TestMessageOfficeAndPDF checks that Office files share the message's
// limits with PDFs: MaxMessageText and MaxAttachments.
//
// Counter-proof: pass MaxText instead of maxText to e.office in attachment
// and the message keeps more than MaxMessageText.
func TestMessageOfficeAndPDF(t *testing.T) {
	noOfficeDeadline(t)
	big := ot.DOCX(ot.P(strings.Repeat("w", 250<<10)))
	parts := []part{attach("application/pdf", "first.pdf", pdftest.Text("Pdfword"))}
	for i := range 5 {
		parts = append(parts, attach(ctDOCX, fmt.Sprintf("big%d.docx", i), big))
	}
	got := extractMessage(t, message(parts...))
	total := 0
	for _, r := range got {
		total += len(r.Text)
	}
	if total != MaxMessageText || got[0].Text != "Pdfword" || got[len(got)-1].Status != StatusTruncated {
		t.Errorf("%d results, %d bytes", len(got), total)
	}
	parts = nil
	for i := range 25 {
		if i%2 == 0 {
			parts = append(parts, attach(ctDOCX, fmt.Sprintf("f%d.docx", i), ot.DOCX(ot.P("x"))))
		} else {
			parts = append(parts, attach("application/pdf", fmt.Sprintf("f%d.pdf", i), pdftest.Text("y")))
		}
	}
	if got := extractMessage(t, message(parts...)); len(got) != MaxAttachments || got[19].Filename != "f19.pdf" {
		t.Errorf("%d results", len(got))
	}
}

// TestMessageOfficeUnreached checks the Office flag of attachments the
// message deadline left unread: set for an Office file (declared, or named
// like one and shaped like one), not for others, and a file only named like
// one gives no row.
//
// Counter-proof: set Office to false in unreached and the test fails.
func TestMessageOfficeUnreached(t *testing.T) {
	ctx := newDeadlineCtx()
	setHooks(t, pdfHooks{start: ctx.expire})
	raw := message(
		attach("application/pdf", "first.pdf", pdftest.Text("first")),
		attach(ctDOCX, "later.docx", ot.DOCX(ot.P("Laterword"))),
		attach("application/octet-stream", "named.xlsx", ot.XLSX(nil, nil, "")),
		attach("application/octet-stream", "fake.pptx", []byte("not an office file")),
		attach("text/plain", "later.txt", []byte("later")),
	)
	got, err := shared.Message(ctx, strings.NewReader(raw), Options{})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, r := range got {
		lines = append(lines, fmt.Sprintf("%s %s %v", r.Filename, r.Status, r.Office))
	}
	want := `first.pdf timeout false,later.docx timeout true,named.xlsx timeout true,later.txt timeout false`
	if strings.Join(lines, ",") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(lines, ","), want)
	}
}

// switchCtx is a context whose Done channel is closed and whose Err turns
// to err when the test calls expire.
type switchCtx struct {
	context.Context
	err  error
	done chan struct{}
	once sync.Once
}

func newSwitchCtx(err error) *switchCtx {
	return &switchCtx{Context: context.Background(), err: err, done: make(chan struct{})}
}

func (c *switchCtx) expire()                     { c.once.Do(func() { close(c.done) }) }
func (c *switchCtx) Done() <-chan struct{}       { return c.done }
func (c *switchCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *switchCtx) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// TestOfficeTimeoutAndCancel checks the deadline and a cancel, also when
// they stop a read that ended inside a multi-byte character.
//
// Counter-proofs: drop the ctx check in capReader and "deadline" gives ok;
// classify by errors.Is(err, context.DeadlineExceeded) on the decoder's
// error only, without the recorded error, and "deadline inside a rune"
// gives failed and "cancel inside a rune" a failed result instead of the
// error.
func TestOfficeTimeoutAndCancel(t *testing.T) {
	raw := message(attach(ctDOCX, "a.docx", ot.DOCX(ot.P("Timeword"))))
	t.Run("deadline", func(t *testing.T) {
		old := messageTimeout
		messageTimeout = time.Nanosecond
		t.Cleanup(func() { messageTimeout = old })
		var octx context.Context
		setOfficeHook(t, &officeHooks.withTimeout, func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
			c, cancel := context.WithTimeout(ctx, d)
			octx = c
			return c, cancel
		})
		setOfficeHook(t, &officeHooks.read, func(string, int64) { <-octx.Done() })
		got := extractMessage(t, raw)
		if len(got) != 1 || got[0].Status != StatusTimeout || got[0].Text != "" || !got[0].Office {
			t.Errorf("%+v", got)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		noOfficeDeadline(t)
		ctx, cancel := context.WithCancel(context.Background())
		setOfficeHook(t, &officeHooks.read, func(string, int64) { cancel() })
		if res, err := shared.Message(ctx, strings.NewReader(raw), Options{}); !errors.Is(err, context.Canceled) || res != nil {
			t.Errorf("%v, %v", res, err)
		}
	})
	head, tail := ot.WordSplit(ot.P("first") + `<w:p><w:r><w:t>`)
	prefix := int64(len(head))
	cjk := docEntry([]byte(head+strings.Repeat("中", (2<<20)/3)+`</w:t></w:r></w:p>`+tail), true)
	rawCJK := message(attach(ctDOCX, "cjk.docx", cjk))
	for _, c := range []struct {
		name string
		err  error
	}{{"deadline inside a rune", context.DeadlineExceeded}, {"cancel inside a rune", context.Canceled}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := newSwitchCtx(c.err)
			setOfficeHook(t, &officeHooks.withTimeout, func(context.Context, time.Duration) (context.Context, context.CancelFunc) {
				return ctx, func() {}
			})
			cut := int64(0)
			setOfficeHook(t, &officeHooks.read, func(part string, n int64) {
				if part == "word/document.xml" && cut == 0 && n > prefix && (n-prefix)%3 != 0 {
					cut = n
					ctx.expire()
				}
			})
			got, err := shared.Message(context.Background(), strings.NewReader(rawCJK), Options{})
			if cut == 0 {
				t.Fatal("no read ended inside a rune")
			}
			if errors.Is(c.err, context.Canceled) {
				if !errors.Is(err, context.Canceled) || got != nil {
					t.Errorf("%+v, %v", got, err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].Status != StatusTimeout || got[0].Text != "" {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}

// TestOfficePanicIsFailed checks that a panic in the reader is a status.
//
// Counter-proof: remove the recover in Extractor.office and the test binary
// dies.
func TestOfficePanicIsFailed(t *testing.T) {
	setOfficeHook(t, &officeHooks.read, func(string, int64) { panic("injected") })
	if res := readOffice(t, ot.DOCX(ot.P("Panicword"))); res.Status != StatusFailed || res.Text != "" {
		t.Errorf("%s %q", res.Status, res.Text)
	}
}
