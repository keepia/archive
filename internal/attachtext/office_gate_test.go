package attachtext

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	ot "github.com/pklnx/archivum/internal/attachtext/officetest"
)

// TestOfficeGateMeasurements prints the memory and time of the worst
// Office files the limits allow (#127, plan section 8.12). It is skipped
// unless ATTACHTEXT_MEASURE=1, and needs Linux (/proc). Like
// TestGateMeasurements, every figure comes from a fresh process for one
// file: the peak is VmHWM after reading minus VmRSS before the file was
// read (so it includes the file itself, which mime already holds in
// production), with VmHWM reset first. It fails when a peak is over 160
// MiB or a file takes more than 15 seconds.
//
// Counter-proofs: set maxOfficePartBytes to 64 MiB for one run and the
// largest-node cases go over 160 MiB; never cut at maxXMLAttrs and the
// three a="" cases do; drop the reset at "<" in tagScan and the case after
// a comment does; never stop at maxXMLNamespaces and the case of distinct
// prefixes does; never cut at maxXMLProcInst and the two cases of an XML
// declaration do.
func TestOfficeGateMeasurements(t *testing.T) {
	if phase := os.Getenv("ATTACHTEXT_MEASURE_PHASE"); phase != "" {
		measureOfficePhase(t, phase)
		return
	}
	if os.Getenv("ATTACHTEXT_MEASURE") != "1" {
		t.Skip("set ATTACHTEXT_MEASURE=1 to measure")
	}
	t.Logf("GOOS/GOARCH %s/%s, NumCPU %d, GOMAXPROCS %d, part cap %d MiB", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0), maxOfficePartBytes>>20)
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct{ name, path string }{
		{"largest text node", write("node.docx", gateNodeDocx(`<w:p><w:r><w:t>`, `</w:t></w:r></w:p>`))},
		{"largest attribute", write("attr.docx", gateNodeDocx(`<w:p w:rsidR="`, `"/>`))},
		{"largest comment", write("comment.docx", gateNodeDocx(`<!--`, `-->`))},
		{"text node of 0xFF", write("ff.docx", gateFFDocx())},
		{"text node of UTF-16LE CJK", write("cjk.docx", gateCJKDocx())},
		{"directory of 10,000 entries and the largest node", write("dir.docx", gateDirectoryDocx())},
		{"6 parts of the part cap", write("parts.docx", gatePartsDocx(6))},
		{"4,000,000 tokens", write("tokens.docx", docEntry([]byte(ot.WordDocument(strings.Repeat("<a/>", maxXMLTokens/2+1))), true))},
		{"25 MiB PPTX, 300 slides and images", write("big.pptx", gatePPTX())},
		{"ratio bomb (1 GiB)", write("bomb.docx", gateBomb())},
		{"part cap of a=\"\" in one start tag", write("attrs.docx", docEntry(gateAttrs(), true))},
		{"directory of 10,000 entries and the part cap of a=\"\"", write("dirattrs.docx", gateDirectoryAttrsDocx())},
		{"part cap of a=\"\" after a comment with > and a quote", write("commentattrs.docx", docEntry(gateAttrsAfter(`<!-- > <a " -->`), true))},
		{"250 levels of 1,024 namespace declarations", write("xmlns.docx", docEntry(gateNamespaces(250), true))},
		{"directory of 10,000 entries and 254 levels of 1,024 distinct namespace prefixes", write("dirxmlns.docx", gateWithDirectory(gateDistinctNamespaces()))},
		{"directory of 10,000 entries and an undefined entity of the part cap", write("direntity.docx", gateWithDirectory(gateFill(`<w:p><w:r><w:t>&`, `;</w:t></w:r></w:p>`, func(n int) []byte { return letters(n, 9) })))},
		{"directory of 10,000 entries and an invalid element name of the part cap", write("dirname.docx", gateWithDirectory(gateFill(`<`, `/>`, highBytes)))},
		{"directory of 10,000 entries and an end tag that does not match, two names of half the part cap", write("dirmismatch.docx", gateWithDirectory(gateMismatch()))},
		{"directory of 10,000 entries and a character reference of the part cap", write("dirreference.docx", gateWithDirectory(gateFill(`<w:p><w:r><w:t>&#`, `;</w:t></w:r></w:p>`, decimalDigits)))},
		{"directory of 10,000 entries and an XML declaration whose version fills the part cap", write("dirversion.docx", gateWithDirectory(gateFill(`<?xml version="`, `"?>`, highBytes)))},
		{"directory of 10,000 entries and an XML declaration whose encoding fills the part cap", write("direncoding.docx", gateWithDirectory(gateFill(`<?xml version="1.0" encoding="`, `"?>`, highBytes)))},
	}
	for _, env := range [][]string{{"GOMAXPROCS=2"}, {"GOMAXPROCS=2", "GOMEMLIMIT=384MiB"}} {
		for _, c := range cases {
			fi, err := os.Stat(c.path)
			if err != nil {
				t.Fatal(err)
			}
			r := child(t, "office", append([]string{"ATTACHTEXT_DOC=" + c.path}, env...)...)
			peak, _ := r["peakMiB"].(float64)
			secs, _ := r["seconds"].(float64)
			t.Logf("| %s %v | %.1f MiB file | %s | peak +%.1f MiB (without the file +%.1f MiB) | %.2f s |", c.name, env, float64(fi.Size())/(1<<20), r["status"], peak, peak-float64(fi.Size())/(1<<20), secs)
			if peak > 160 || secs > 15 {
				t.Errorf("%s %v: peak %.1f MiB, %.2f s", c.name, env, peak, secs)
			}
		}
	}
}

func measureOfficePhase(t *testing.T, phase string) {
	if phase != "office" {
		t.Fatalf("phase %q", phase)
	}
	e := New(nil)
	ctx := context.Background()
	settle()
	base := procStatus(t, "VmRSS")
	resetPeak(t)
	data, err := os.ReadFile(os.Getenv("ATTACHTEXT_DOC"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := e.Office(ctx, data, ctDOCX)
	if err != nil {
		t.Fatal(err)
	}
	secs := time.Since(start).Seconds()
	peak := procStatus(t, "VmHWM")
	runtime.KeepAlive(data)
	report(t, map[string]any{"peakMiB": mib(peak - base), "baselineMiB": mib(base), "status": res.Status, "seconds": secs})
}

// letters returns n random letters of four kinds: packs about 4:1, far
// below the ratio cap.
func letters(n int, seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, seed+1))
	b := make([]byte, n)
	for i := range b {
		b[i] = "abcd"[rng.IntN(4)]
	}
	return b
}

// huffman packs data with Huffman coding only (fast, about 4:1 for
// letters).
func huffman(name string, data []byte) ot.Entry {
	var b bytes.Buffer
	fw, _ := flate.NewWriter(&b, flate.HuffmanOnly)
	_, _ = fw.Write(data)
	_ = fw.Close()
	return ot.Entry{Name: name, Raw: true, Method: zip.Deflate, Data: b.Bytes(), CRC: crc32.ChecksumIEEE(data), Size: uint64(len(data))}
}

// gateNode returns a document.xml with one node of the part cap's size
// between open and closing (it is cut at the cap).
func gateNode(open, closing string) []byte {
	head, tail := ot.WordSplit(ot.P("Gateword") + open)
	return append(append([]byte(head), letters(maxOfficePartBytes, 1)...), closing+tail...)
}

func gateNodeDocx(open, closing string) []byte {
	entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain})
	entries[len(entries)-1] = huffman("word/document.xml", gateNode(open, closing))
	return ot.Zip(entries...)
}

func gateFFDocx() []byte {
	head, tail := ot.WordSplit(`<w:p><w:r><w:t>`)
	return docEntry([]byte(head+strings.Repeat("\xff", maxOfficePartBytes)+`</w:t></w:r></w:p>`+tail), true)
}

func gateCJKDocx() []byte {
	head, tail := ot.WordSplit(ot.P("Gateword") + `<w:p><w:r><w:t>`)
	head = strings.Replace(head, `encoding="UTF-8"`, `encoding="UTF-16"`, 1)
	return docEntry(ot.UTF16LE(head+strings.Repeat("中", maxOfficePartBytes/2)+`</w:t></w:r></w:p>`+tail), true)
}

func gateDirectoryDocx() []byte {
	entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: string(gateNode(`<w:p><w:r><w:t>`, `</w:t></w:r></w:p>`))})
	return ot.BigDirectory(MaxOfficeSize-1024, maxOfficeEntries-len(entries), entries...)
}

func gatePartsDocx(n int) []byte {
	parts := []ot.Part{{Name: "word/document.xml", ContentType: ot.DocxMain, XML: ot.WordDocument(ot.P("Gateword"))}}
	for i := range n {
		parts = append(parts, ot.Part{Name: fmt.Sprintf("word/header%d.xml", i+1), ContentType: ot.Header})
	}
	entries := ot.OOXMLEntries(parts...)
	head := `<w:hdr xmlns:w="` + ot.NSW + `"><w:p w:rsidR="`
	for i := range entries {
		if strings.HasPrefix(entries[i].Name, "word/header") {
			data := append(append([]byte(head), letters(maxOfficePartBytes, uint64(i))...), `"/></w:hdr>`...)
			entries[i] = huffman(entries[i].Name, data)
		}
	}
	return ot.Zip(entries...)
}

func gatePPTX() []byte {
	text := strings.Repeat("Rechnungsposition Menge Einzelpreis Gesamtpreis Mehrwertsteuer ", 4)
	parts := []ot.Part{{Name: "ppt/presentation.xml", ContentType: ot.PptxMain, XML: `<p:presentation xmlns:p="` + ot.NSP + `"/>`}}
	for i := range 300 {
		var paras []string
		for j := range 10 {
			paras = append(paras, fmt.Sprintf("%d.%d %s", i+1, j+1, text))
		}
		parts = append(parts, ot.Part{Name: fmt.Sprintf("ppt/slides/slide%d.xml", i+1), ContentType: ot.Slide, XML: ot.SlideXML("sld", paras...)})
	}
	entries := ot.OOXMLEntries(parts...)
	size := len(ot.Zip(entries...))
	rng := rand.New(rand.NewPCG(7, 8))
	for i := 0; size < MaxOfficeSize-(1<<20); i++ {
		img := make([]byte, min(1<<20, MaxOfficeSize-(1<<20)-size))
		for j := range img {
			img[j] = byte(rng.Uint32())
		}
		entries = append(entries, ot.Entry{Name: fmt.Sprintf("ppt/media/image%d.png", i+1), Data: img, Stored: true})
		size += len(img) + 100
	}
	return ot.Zip(entries...)
}

func gateBomb() []byte {
	head, tail := ot.WordSplit(ot.P("Gateword") + `<w:p><w:r><w:instrText>`)
	entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain})
	entries[len(entries)-1] = ot.BombEntry("word/document.xml", []byte(head), 'a', 1<<30, []byte(`</w:instrText></w:r></w:p>`+tail))
	return ot.Zip(entries...)
}

// gateAttrs returns a document.xml whose one start tag carries a=""
// attributes up to the part cap (cut at maxXMLAttrs).
func gateAttrs() []byte { return gateAttrsAfter("") }

// gateAttrsAfter is gateAttrs with prefix before the start tag.
func gateAttrsAfter(prefix string) []byte {
	head, tail := ot.WordSplit(ot.P("Gateword") + prefix + `<w:p`)
	n := (maxOfficePartBytes - len(head)) / len(` a=""`)
	return []byte(head + strings.Repeat(` a=""`, n) + `/>` + tail)
}

func gateDirectoryAttrsDocx() []byte {
	entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: string(gateAttrs()), Stored: true})
	return ot.BigDirectory(MaxOfficeSize-1024, maxOfficeEntries-len(entries), entries...)
}

// gateNamespaces returns a document.xml with depth nested elements, each
// declaring maxXMLAttrs namespace prefixes: the decoder keeps every
// declaration of the open elements.
func gateNamespaces(depth int) []byte {
	var decls strings.Builder
	for i := range maxXMLAttrs {
		fmt.Fprintf(&decls, ` xmlns:n%d="u%d"`, i, i)
	}
	var b strings.Builder
	b.WriteString(ot.P("Gateword"))
	for range depth {
		b.WriteString(`<x` + decls.String() + `>`)
	}
	b.WriteString("Deepword")
	for range depth {
		b.WriteString(`</x>`)
	}
	return []byte(ot.WordDocument(b.String()))
}

// gateWithDirectory puts doc as word/document.xml (deflated) behind a
// directory of maxOfficeEntries entries, in a file just under
// MaxOfficeSize.
func gateWithDirectory(doc []byte) []byte {
	entries := ot.OOXMLEntries(ot.Part{Name: "word/document.xml", ContentType: ot.DocxMain, XML: string(doc)})
	return ot.BigDirectory(MaxOfficeSize-1024, maxOfficeEntries-len(entries), entries...)
}

// gateFill returns a document.xml just under the part cap: open, filler
// bytes, closing, after a first paragraph. The decoder's error on it
// quotes the filler (an undefined entity, an invalid name, or the version
// or encoding of an XML declaration, which tagScan cuts first).
func gateFill(open, closing string, filler func(int) []byte) []byte {
	head, tail := ot.WordSplit(ot.P("Gateword") + open)
	n := maxOfficePartBytes - len(head) - len(closing) - len(tail) - 64
	return append(append([]byte(head), filler(n)...), closing+tail...)
}

// highBytes returns n bytes of four kinds >= 0x80: name bytes to the
// decoder, which refuses them as invalid UTF-8 only once the name ends.
func highBytes(n int) []byte {
	b := letters(n, 3)
	for i := range b {
		b[i] += 0x80 - 'a'
	}
	return b
}

// decimalDigits returns n random digits: a character reference of them
// costs one copy more than an undefined entity, which strconv keeps in its
// range error.
func decimalDigits(n int) []byte {
	b := letters(n, 21)
	for i := range b {
		b[i] = '0' + (b[i]-'a')*2 + 1
	}
	return b
}

// gateMismatch returns a document.xml whose element of a name of half the
// part cap is closed by an end tag of another such name.
func gateMismatch() []byte {
	head, tail := ot.WordSplit(ot.P("Gateword") + `<`)
	half := (maxOfficePartBytes - len(head) - len(tail) - 64) / 2
	return []byte(head + string(letters(half, 11)) + `></` + string(letters(half, 12)) + `>` + tail)
}

// gateDistinctNamespaces returns a document.xml with 254 nested elements
// (the document and body make 256), each declaring maxXMLAttrs prefixes
// that are all distinct, with values that fill the part cap: without
// maxXMLNamespaces the decoder would keep all 260,096 declarations.
func gateDistinctNamespaces() []byte {
	const depth = maxXMLDepth - 2
	head, tail := ot.WordSplit(ot.P("Gateword"))
	per := (maxOfficePartBytes - len(head) - len(tail) - depth*len(`<x></x>`) - 4096) / (depth * maxXMLAttrs)
	val := strings.Repeat("v", max(1, per-len(` xmlns:p000000=""`)))
	var b strings.Builder
	b.WriteString(head)
	k := 0
	for range depth {
		b.WriteString("<x")
		for range maxXMLAttrs {
			fmt.Fprintf(&b, ` xmlns:p%06d="%s"`, k, val)
			k++
		}
		b.WriteString(">")
	}
	b.WriteString("Deepword")
	b.WriteString(strings.Repeat("</x>", depth))
	b.WriteString(tail)
	return []byte(b.String())
}
