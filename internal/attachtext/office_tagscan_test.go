package attachtext

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// The differential property of tagScan (see its invariant): the same bytes
// go through the chain of officeDoc.part (BOM transform, capReader with its
// tagScan) and on to a real encoding/xml decoder set up as in readXML, with
// the Reads split at chosen sizes. The scanner runs with small caps, so a
// scanner that falls a single attribute or byte behind the decoder shows.
// For every start tag the decoder hands out, the scanner must have counted
// at least as many attributes or have cut before it: so no start tag the
// decoder returns has more than maxAttrs attributes. For every processing
// instruction the decoder hands out, its bytes in the input, "<?" and "?>"
// included, are at most maxPI.

// tagScanChunker hands out the capReader's bytes in Reads of the given
// sizes, then of any size (the decoder's buffer).
type tagScanChunker struct {
	r     io.Reader
	sizes []int
}

func (c *tagScanChunker) Read(p []byte) (int, error) {
	if len(c.sizes) > 0 {
		if n := c.sizes[0]; n < len(p) {
			p = p[:max(n, 1)]
		}
		c.sizes = c.sizes[1:]
	}
	return c.r.Read(p)
}

// checkTagScan runs data through the chain and reports the first start
// tag or processing instruction that got past the caps, or "".
func checkTagScan(data []byte, maxAttrs, maxPI int, sizes []int) string {
	decoded := transform.NewReader(bytes.NewReader(data), unicode.BOMOverride(transform.Nop))
	var total int64
	cr := &capReader{r: decoded, ctx: context.Background(), part: "p", total: &total, packed: &countReader{},
		tag: tagScan{maxAttrs: maxAttrs, maxPI: maxPI}}
	dec := xml.NewDecoder(&tagScanChunker{r: cr, sizes: sizes})
	dec.Strict = true
	dec.Entity = nil
	dec.AutoClose = nil
	dec.CharsetReader = charsetReader
	for {
		from := dec.InputOffset()
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(t.Attr) > maxAttrs {
				return fmt.Sprintf("start tag <%s> at %d with %d attributes, cap %d", t.Name.Local, from, len(t.Attr), maxAttrs)
			}
		case xml.ProcInst:
			if n := dec.InputOffset() - from; n > int64(maxPI) {
				return fmt.Sprintf("processing instruction <?%.20s at %d of %d bytes, cap %d", t.Target, from, n, maxPI)
			}
		}
	}
}

// tagScanShapes are the bypasses found so far, at caps of 2 attributes and
// 32 bytes of a processing instruction, each followed by a start tag one
// over the attribute cap (or a processing instruction over its cap).
var tagScanShapes = []string{
	// A false processing instruction after a ">" in a comment or CDATA
	// section, ended by a "?>" in the next start tag's first value.
	`<r><!-- > <? --><e x="?>" a="" b=""/></r>`,
	`<r><![CDATA[x > <?]]><e x="?>" a="" b=""/></r>`,
	`<r><!-- > <?x --><e x='?>' a="" b=""/></r>`,
	// A ">" and a quote in other markup.
	`<r><!-- > <a " --><e a="" b="" c=""/></r>`,
	`<r><?x > <a " ?><e a="" b="" c=""/></r>`,
	`<r><![CDATA[> <a ']]><e a="" b="" c=""/></r>`,
	`<!DOCTYPE r SYSTEM "a> <? x"><r><e x="?>" a="" b=""/></r>`,
	`<!DOCTYPE r SYSTEM "a> <a '"><r><e a="" b="" c=""/></r>`,
	// Quoted ">", "=" and "?>" in values.
	`<r><e a=">" b="'" c="="/></r>`,
	`<r><e a="?>" b="?>" c="?>"/></r>`,
	`<?x ?><r><e x="?>" a="" b=""/></r>`,
	// Processing instructions: ">" does not end one, nor does a "<?"
	// inside start a new one; long version and encoding.
	`<r><?x aaaaaaaa > aaaaaaaa > aaaaaaaa?></r>`,
	`<r><?x aaaaaaaaaaaaaaa <? aaaaaaaaaaaaaaa ?></r>`,
	`<?xml version="` + strings.Repeat("\x80", 40) + `"?><r/>`,
	`<?xml version="1.0" encoding="` + strings.Repeat("\x80", 40) + `"?><r/>`,
	`<r><!-- > <? --><?x aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa?></r>`,
	`<r><?x a=b c=d e=f?></r>`,
}

// tagScanUTF16 encodes s as UTF-16 with a byte order mark, as the
// transform before the decoder expects it.
func tagScanUTF16(s string, big bool) []byte {
	var order binary.AppendByteOrder = binary.LittleEndian
	b := []byte{0xff, 0xfe}
	if big {
		order, b = binary.BigEndian, []byte{0xfe, 0xff}
	}
	for _, u := range utf16.Encode([]rune(strings.ToValidUTF8(s, "\uFFFD"))) {
		b = order.AppendUint16(b, u)
	}
	return b
}

func TestTagScanDifferential(t *testing.T) {
	t.Run("shapes split at every offset", func(t *testing.T) {
		for _, s := range tagScanShapes {
			for _, data := range [][]byte{[]byte(s), tagScanUTF16(s, false), tagScanUTF16(s, true)} {
				for at := 0; at <= len(data); at++ {
					for _, sizes := range [][]int{{at}, {at, 1, 1, 1}, {1, at}} {
						if bad := checkTagScan(data, 2, 32, sizes); bad != "" {
							t.Fatalf("%q split %v: %s", s, sizes, bad)
						}
					}
				}
			}
		}
	})
	t.Run("generated", func(t *testing.T) {
		n := 100_000
		if testing.Short() {
			n = 5_000
		}
		for seed := range uint64(n) {
			rng := rand.New(rand.NewPCG(seed, 0x7a67))
			doc := genTagScanDoc(rng)
			maxAttrs, maxPI := 1+rng.IntN(8), 8+rng.IntN(120)
			data := []byte(doc)
			switch rng.IntN(6) {
			case 0:
				data = tagScanUTF16(doc, false)
			case 1:
				data = tagScanUTF16(doc, true)
			}
			sizes := make([]int, rng.IntN(8))
			for i := range sizes {
				sizes[i] = 1 + rng.IntN(24)
			}
			if bad := checkTagScan(data, maxAttrs, maxPI, sizes); bad != "" {
				t.Fatalf("seed %d, caps %d/%d, splits %v: %s\n%q", seed, maxAttrs, maxPI, sizes, bad, data)
			}
		}
	})
}

// FuzzTagScan is TestTagScanDifferential for arbitrary bytes, caps and
// Read sizes. CI runs the seeds.
//
// Counter-proofs (go test -overlay with the mutation; each fails a seed,
// the shapes or the generated documents): let a "<" in state 4 not
// restart the scan (the false processing instruction of round 4); let a
// "<" in a start tag not restart it (the comment with a quote); never
// open a quote in a start tag (a quoted ">" ends the tag); end the budget
// at any ">"; restart the budget at every "<?"; drop the budget.
func FuzzTagScan(f *testing.F) {
	for i, s := range tagScanShapes {
		f.Add([]byte(s), uint16(1|24<<3), uint64(i))
		f.Add(tagScanUTF16(s, i%2 == 0), uint16(1|24<<3), uint64(i)<<8|3)
	}
	f.Fuzz(func(t *testing.T, data []byte, caps uint16, split uint64) {
		maxAttrs, maxPI := 1+int(caps&7)%5, 8+int(caps>>3)%120
		rng := rand.New(rand.NewPCG(split, split>>32))
		sizes := make([]int, int(split%9))
		for i := range sizes {
			sizes[i] = 1 + rng.IntN(32)
		}
		if bad := checkTagScan(data, maxAttrs, maxPI, sizes); bad != "" {
			t.Fatalf("caps %d/%d, splits %v: %s", maxAttrs, maxPI, sizes, bad)
		}
	})
}

// genTagScanDoc returns a document the decoder mostly accepts, built from
// the pieces that have put the scanner out of step before: ">", quotes,
// "<?", "?>", "=" and "<" in comments, CDATA sections, processing
// instructions, DOCTYPE system ids and attribute values.
func genTagScanDoc(rng *rand.Rand) string {
	pick := func(s ...string) string { return s[rng.IntN(len(s))] }
	junk := func(avoid string, pieces ...string) string {
		var b strings.Builder
		for range rng.IntN(8) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		return strings.ReplaceAll(b.String(), avoid, "")
	}
	markup := []string{" ", "a", ">", "<", "<?", "<?x", "?>", `"`, "'", "<a ", "<a \"", "=", "a=", "<!", "</", "]]>", "<![CDATA[", "-", "?", "<e x=\"", strings.Repeat("y", 1+rng.IntN(40))}
	value := func(q string) string {
		v := junk("<", ">", "?>", "?", "=", "'", `"`, "/>", "-->", "]]>", "&gt;", "a", strings.Repeat("v", rng.IntN(30)))
		return strings.ReplaceAll(strings.ReplaceAll(v, q, ""), "&", "&amp;")
	}
	var b strings.Builder
	if rng.IntN(3) == 0 {
		b.WriteString(pick(`<?xml version="1.0"?>`, `<?xml version="1.0" encoding="UTF-8"?>`, `<?xml version="1.0" encoding="utf-16"?>`))
	}
	if rng.IntN(4) == 0 {
		q := pick(`"`, "'")
		b.WriteString(`<!DOCTYPE r SYSTEM ` + q + strings.ReplaceAll(junk("[", markup...), q, "") + q + `>`)
	}
	var open []string
	b.WriteString("<r>")
	open = append(open, "r")
	for range 3 + rng.IntN(20) {
		switch rng.IntN(9) {
		case 0, 1:
			name := pick("e", "w:p", "x")
			b.WriteString("<" + name)
			for i := range rng.IntN(7) {
				q := pick(`"`, "'")
				fmt.Fprintf(&b, "%sa%d%s=%s%s%s", pick(" ", "\n", "  "), i, pick("", " "), pick("", " "), q, value(q)+q)
			}
			if rng.IntN(2) == 0 {
				b.WriteString("/>")
			} else {
				b.WriteString(">")
				open = append(open, name)
			}
		case 2:
			if len(open) > 1 {
				b.WriteString("</" + open[len(open)-1] + ">")
				open = open[:len(open)-1]
			}
		case 3:
			b.WriteString("<!--" + strings.TrimSuffix(junk("--", markup...), "-") + "-->")
		case 4:
			b.WriteString("<![CDATA[" + junk("]]>", markup...) + "]]>")
		case 5:
			b.WriteString("<?" + pick("x", "pi", "a-b") + pick(" ", "") + strings.TrimSuffix(junk("?>", markup...), "?") + "?>")
		case 6:
			b.WriteString(pick("text", "a=b", "?", "&gt;", "x > y", "' \"", strings.Repeat("t", rng.IntN(50))))
		case 7:
			// A long processing instruction, around the budget.
			b.WriteString("<?x " + strings.Repeat(pick("y", ">", "<", "=", "\""), 4+rng.IntN(70)) + "?>")
		case 8:
			// A start tag with many attributes, around the cap.
			b.WriteString("<e")
			for i := range rng.IntN(8) {
				fmt.Fprintf(&b, ` a%d=%s`, i, pick(`""`, `"?>"`, `">"`, `'"'`))
			}
			b.WriteString("/>")
		}
	}
	for i := len(open) - 1; i >= 0; i-- {
		b.WriteString("</" + open[i] + ">")
	}
	return b.String()
}
